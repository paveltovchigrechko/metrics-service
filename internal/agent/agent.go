package agent

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"math/rand"
	"net"
	"net/http"
	"runtime"
	"sync"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/paveltovchigrechko/metrics-service/internal/config"
	"github.com/paveltovchigrechko/metrics-service/internal/encryption"
	"github.com/paveltovchigrechko/metrics-service/internal/hashing"
	"github.com/paveltovchigrechko/metrics-service/internal/model"
	pb "github.com/paveltovchigrechko/metrics-service/internal/proto"
	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/mem"
	"google.golang.org/grpc"
)

const (
	textPlain       = "text/plain"
	applicationJSON = "application/json"
	gzipEncoding    = "gzip"
	realIPHeader    = "X-Real-IP"
	reqTimeout      = 5 * time.Second
)

var errNoHostIP = errors.New("no non-loopback host address found")

type Agent struct {
	m         *runtime.MemStats
	client    *resty.Client
	cfg       *config.AgentConfig
	publicKey *rsa.PublicKey // nil when encryption is disabled

	// gRPC transport, set only if cfg.GRPCAddress is not empty.
	grpcConn    *grpc.ClientConn
	grpcClient  pb.MetricsClient
	grpcTimeout time.Duration

	mu sync.Mutex

	// Runtime metrics
	Alloc         uint64
	BuckHashSys   uint64
	Frees         uint64
	GCCPUFraction float64
	GCSys         uint64
	HeapAlloc     uint64
	HeapIdle      uint64
	HeapInuse     uint64
	HeapObjects   uint64
	HeapReleased  uint64
	HeapSys       uint64
	LastGC        uint64
	Lookups       uint64
	Mallocs       uint64
	MCacheInuse   uint64
	MCacheSys     uint64
	MSpanInuse    uint64
	MSpanSys      uint64
	NextGC        uint64
	NumForcedGC   uint32
	NumGC         uint32
	OtherSys      uint64
	PauseTotalNs  uint64
	StackInuse    uint64
	StackSys      uint64
	Sys           uint64
	TotalAlloc    uint64

	PollCount   int64
	RandomValue float64

	// Metrics from gopsutil
	TotalMemory     float64
	FreeMemory      float64
	CPUUtilizations []float64
}

// NewAgent creates an agent for cfg. If cfg.CryptoKey is set, it loads the
// public key from that file and encrypts every request sent to the server.
// If cfg.GRPCAddress is set, the agent sends metrics over gRPC instead of HTTP;
// then call Close after Run returns.
func NewAgent(cfg *config.AgentConfig) (*Agent, error) {
	var publicKey *rsa.PublicKey
	if cfg.CryptoKey != "" {
		var err error
		publicKey, err = encryption.LoadPublicKey(cfg.CryptoKey)
		if err != nil {
			return nil, fmt.Errorf("load crypto key: %w", err)
		}
	}

	m := new(runtime.MemStats)

	var (
		grpcConn   *grpc.ClientConn
		grpcClient pb.MetricsClient
	)
	if cfg.GRPCAddress != "" {
		var err error
		grpcConn, err = newGRPCClient(cfg)
		if err != nil {
			return nil, err
		}
		grpcClient = pb.NewMetricsClient(grpcConn)
	}

	c := resty.New().
		SetTimeout(reqTimeout).
		SetRetryCount(3).
		SetRetryWaitTime(1 * time.Second).
		SetRetryMaxWaitTime(5 * time.Second).
		AddRetryCondition(func(r *resty.Response, err error) bool {
			return err != nil
		})

	a := &Agent{
		m:           m,
		client:      c,
		cfg:         cfg,
		publicKey:   publicKey,
		grpcConn:    grpcConn,
		grpcClient:  grpcClient,
		grpcTimeout: grpcCallTimeout,
		PollCount:   0,
		RandomValue: calcNewRandomValue(),
	}
	// The X-Real-IP header is set before every attempt of a request.
	c.SetPreRequestHook(a.setRealIPHeader)

	return a, nil
}

// Run collects and reports metrics until ctx is cancelled. A batch that is
// already queued or being sent is still delivered before Run returns.
func (a *Agent) Run(ctx context.Context) {
	metricsChan := make(chan []model.Metrics, a.cfg.RateLimit)

	var wg sync.WaitGroup

	for i := 0; i < a.cfg.RateLimit; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for metrics := range metricsChan {
				if err := a.send(metrics); err != nil {
					log.Printf("failed to send metrics: %v", err)
				}
			}
		}()
	}

	// Separate goroutines for runtime and PSU metrics and reporting.
	go a.collectRuntimeMetrics(ctx, a.cfg.PollInterval)
	go a.collectPSUMetrics(ctx, a.cfg.PollInterval)
	a.startReporting(ctx, a.cfg.ReportInterval, metricsChan)
	close(metricsChan)
	wg.Wait()
}

func (a *Agent) collectRuntimeMetrics(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runtime.ReadMemStats(a.m)
			a.updateMetrics()
		}
	}
}

func (a *Agent) collectPSUMetrics(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := a.updatePSUMetrics(); err != nil {
				log.Print("failed to fetch PSU metrics: ", err)
			}
		}
	}
}

func (a *Agent) startReporting(ctx context.Context, interval time.Duration, metricsChan chan<- []model.Metrics) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			metrics := a.buildMetrics()

			select {
			case metricsChan <- metrics:
			case <-ctx.Done():
				metricsChan <- metrics
				return
			}
		}
	}
}

func (a *Agent) updateMetrics() {
	a.mu.Lock()
	defer a.mu.Unlock()

	// Use reflect to copy values?
	a.Alloc = a.m.Alloc
	a.BuckHashSys = a.m.BuckHashSys
	a.Frees = a.m.Frees
	a.GCCPUFraction = a.m.GCCPUFraction
	a.GCSys = a.m.GCSys
	a.HeapAlloc = a.m.HeapAlloc
	a.HeapIdle = a.m.HeapIdle
	a.HeapInuse = a.m.HeapInuse
	a.HeapObjects = a.m.HeapObjects
	a.HeapReleased = a.m.HeapReleased
	a.HeapSys = a.m.HeapSys
	a.LastGC = a.m.LastGC
	a.Lookups = a.m.Lookups
	a.Mallocs = a.m.Mallocs
	a.MCacheInuse = a.m.MCacheInuse
	a.MCacheSys = a.m.MCacheSys
	a.MSpanInuse = a.m.MSpanInuse
	a.MSpanSys = a.m.MSpanSys
	a.NextGC = a.m.NextGC
	a.NumForcedGC = a.m.NumForcedGC
	a.NumGC = a.m.NumGC
	a.OtherSys = a.m.OtherSys
	a.PauseTotalNs = a.m.PauseTotalNs
	a.StackInuse = a.m.StackInuse
	a.StackSys = a.m.StackSys
	a.Sys = a.m.Sys
	a.TotalAlloc = a.m.TotalAlloc

	a.PollCount++
	a.RandomValue = calcNewRandomValue()
}

func (a *Agent) updatePSUMetrics() error {
	v, err := mem.VirtualMemory()
	if err != nil {
		return err
	}

	cpuPercentages, err := cpu.Percent(0, true)
	if err != nil {
		return err
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	a.TotalMemory = float64(v.Total)
	a.FreeMemory = float64(v.Free)
	a.CPUUtilizations = cpuPercentages

	return nil
}

type MetricDescriptor struct {
	Get func(*Agent) *model.Metrics
}

var metricsRegistry = []MetricDescriptor{
	{
		Get: func(a *Agent) *model.Metrics {
			value := float64(a.Alloc)
			m, _ := model.CreateMetrics("Alloc", model.Gauge, 0, value)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			value := float64(a.BuckHashSys)
			m, _ := model.CreateMetrics("BuckHashSys", model.Gauge, 0, value)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			value := float64(a.Frees)
			m, _ := model.CreateMetrics("Frees", model.Gauge, 0, value)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			value := a.GCCPUFraction
			m, _ := model.CreateMetrics("GCCPUFraction", model.Gauge, 0, value)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			value := float64(a.GCSys)
			m, _ := model.CreateMetrics("GCSys", model.Gauge, 0, value)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			value := float64(a.HeapAlloc)
			m, _ := model.CreateMetrics("HeapAlloc", model.Gauge, 0, value)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			value := float64(a.HeapIdle)
			m, _ := model.CreateMetrics("HeapIdle", model.Gauge, 0, value)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			value := float64(a.HeapInuse)
			m, _ := model.CreateMetrics("HeapInuse", model.Gauge, 0, value)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			value := float64(a.HeapObjects)
			m, _ := model.CreateMetrics("HeapObjects", model.Gauge, 0, value)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			value := float64(a.HeapReleased)
			m, _ := model.CreateMetrics("HeapReleased", model.Gauge, 0, value)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			value := float64(a.HeapSys)
			m, _ := model.CreateMetrics("HeapSys", model.Gauge, 0, value)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			value := float64(a.LastGC)
			m, _ := model.CreateMetrics("LastGC", model.Gauge, 0, value)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			value := float64(a.Lookups)
			m, _ := model.CreateMetrics("Lookups", model.Gauge, 0, value)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			value := float64(a.Mallocs)
			m, _ := model.CreateMetrics("Mallocs", model.Gauge, 0, value)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			value := float64(a.MCacheInuse)
			m, _ := model.CreateMetrics("MCacheInuse", model.Gauge, 0, value)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			value := float64(a.MCacheSys)
			m, _ := model.CreateMetrics("MCacheSys", model.Gauge, 0, value)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			value := float64(a.MSpanInuse)
			m, _ := model.CreateMetrics("MSpanInuse", model.Gauge, 0, value)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			value := float64(a.MSpanSys)
			m, _ := model.CreateMetrics("MSpanSys", model.Gauge, 0, value)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			value := float64(a.NextGC)
			m, _ := model.CreateMetrics("NextGC", model.Gauge, 0, value)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			value := float64(a.NumForcedGC)
			m, _ := model.CreateMetrics("NumForcedGC", model.Gauge, 0, value)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			value := float64(a.NumGC)
			m, _ := model.CreateMetrics("NumGC", model.Gauge, 0, value)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			value := float64(a.OtherSys)
			m, _ := model.CreateMetrics("OtherSys", model.Gauge, 0, value)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			value := float64(a.PauseTotalNs)
			m, _ := model.CreateMetrics("PauseTotalNs", model.Gauge, 0, value)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			value := float64(a.StackInuse)
			m, _ := model.CreateMetrics("StackInuse", model.Gauge, 0, value)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			value := float64(a.StackSys)
			m, _ := model.CreateMetrics("StackSys", model.Gauge, 0, value)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			value := float64(a.Sys)
			m, _ := model.CreateMetrics("Sys", model.Gauge, 0, value)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			value := float64(a.TotalAlloc)
			m, _ := model.CreateMetrics("TotalAlloc", model.Gauge, 0, value)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			m, _ := model.CreateMetrics("PollCount", model.Counter, a.PollCount, 0)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			m, _ := model.CreateMetrics("RandomValue", model.Gauge, 0, a.RandomValue)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			m, _ := model.CreateMetrics("TotalMemory", model.Gauge, 0, a.TotalMemory)
			return m
		},
	},
	{
		Get: func(a *Agent) *model.Metrics {
			m, _ := model.CreateMetrics("FreeMemory", model.Gauge, 0, a.FreeMemory)
			return m
		},
	},
}

func (a *Agent) buildMetrics() []model.Metrics {
	a.mu.Lock()
	defer a.mu.Unlock()
	result := make([]model.Metrics, 0, len(metricsRegistry)+len(a.CPUUtilizations))

	for _, md := range metricsRegistry {
		m := md.Get(a)
		result = append(result, *m)
	}

	for i, val := range a.CPUUtilizations {
		coreVal := val
		metricName := fmt.Sprintf("CPUutilization%d", i+1)
		result = append(result, model.Metrics{
			ID:    metricName,
			MType: model.Gauge,
			Value: &coreVal,
		})
	}

	return result
}

// hostIPProbeTimeout limits the TCP connection hostIP opens to the server.
const hostIPProbeTimeout = 2 * time.Second

// hostIP returns the address of this host that the server sees: the local
// address of a TCP connection to the server.
//
// The connection is opened with the same dialer settings and the same name
// resolution as the real request, so it takes the same route and the same
// address family. A name like "localhost" resolves to both 127.0.0.1 and
// ::1: when the server listens on ::1 only, the probe falls back to ::1 as the
// request does, and the address is ::1. Asking the routing table with a UDP
// "connection" does not work here, because it picks the first family without
// trying the server.
//
// If the server cannot be reached right now, no connection can be observed.
// hostIP then falls back to the address of the route to the server, or to the
// first non-loopback interface address. The request fails in that case
// anyway, and its retries ask again (see setRealIPHeader).
func (a *Agent) hostIP() (string, error) {
	target := a.targetAddr()

	if ip, ok := connectionIP(target); ok {
		return ip, nil
	}

	for _, network := range []string{"udp4", "udp"} {
		conn, err := net.Dial(network, target)
		if err != nil {
			continue
		}
		addr, ok := conn.LocalAddr().(*net.UDPAddr)
		conn.Close()
		if ok {
			return addr.IP.String(), nil
		}
	}

	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return "", fmt.Errorf("find host address: %w", err)
	}
	for _, addr := range addrs {
		if ipNet, ok := addr.(*net.IPNet); ok && !ipNet.IP.IsLoopback() {
			return ipNet.IP.String(), nil
		}
	}

	return "", errNoHostIP
}

// connectionIP opens a TCP connection to addr and returns its local IP. The
// connection carries no data and is closed at once.
func connectionIP(addr string) (string, bool) {
	dialer := net.Dialer{Timeout: hostIPProbeTimeout}
	conn, err := dialer.Dial("tcp", addr)
	if err != nil {
		return "", false
	}
	defer conn.Close()

	tcpAddr, ok := conn.LocalAddr().(*net.TCPAddr)
	if !ok {
		return "", false
	}

	return tcpAddr.IP.String(), true
}

// setRealIPHeader puts the host address into the X-Real-IP header. It is a
// pre-request hook of the HTTP client, which runs before every attempt, so a
// retry sends the address of the connection it is about to use and not one
// found before the server came back.
func (a *Agent) setRealIPHeader(_ *resty.Client, r *http.Request) error {
	ip, err := a.hostIP()
	if err != nil {
		return err
	}
	r.Header.Set(realIPHeader, ip)

	return nil
}

func (a *Agent) sendMetricsURL(metrics []*model.Metrics) error {
	for _, m := range metrics {
		url := a.createURLFromMetric(m)
		_, err := a.client.R().
			SetHeader("Content-Type", textPlain).
			Post(url)
		if err != nil {
			return err
		}

	}

	return nil
}

func (a *Agent) sendMetricsJSON(metrics []model.Metrics, gzipCompressed bool) error {
	if len(metrics) == 0 {
		return nil
	}

	rawJSON, err := json.Marshal(metrics)
	if err != nil {
		return err
	}

	payload := rawJSON

	req := a.client.R().
		SetHeader("Content-Type", applicationJSON)

	if gzipCompressed {
		compressedBytes, err := gzipCompressJSON(rawJSON)
		if err != nil {
			return err
		}

		req.SetHeader("Content-Encoding", gzipEncoding)
		payload = compressedBytes
	}

	// The hash is calculated over the encrypted payload, so encrypt first.
	if a.publicKey != nil {
		encrypted, err := encryption.Encrypt(a.publicKey, payload)
		if err != nil {
			return fmt.Errorf("encrypt metrics: %w", err)
		}

		req.SetHeader(encryption.Header, encryption.Scheme)
		payload = encrypted
	}

	// check if we need hashing
	if a.cfg.Key != "" {
		key := []byte(a.cfg.Key)
		sign := hashing.Calculate(payload, key)
		encodedSign := base64.StdEncoding.EncodeToString(sign)
		req.SetHeader("HashSHA256", encodedSign)
	}

	url := fmt.Sprintf("http://%s/updates", a.cfg.ServerAddress)
	resp, err := req.SetBody(payload).Post(url)

	if err != nil {
		return err
	}

	if resp.IsError() {
		return fmt.Errorf("server returned status %s", resp.Status())
	}

	return nil
}

func gzipCompressJSON(body []byte) ([]byte, error) {
	var b bytes.Buffer

	gzWriter, err := gzip.NewWriterLevel(&b, gzip.BestSpeed)
	if err != nil {
		return nil, err
	}

	_, err = gzWriter.Write(body)
	if err != nil {
		gzWriter.Close()
		return nil, err
	}

	if err := gzWriter.Close(); err != nil {
		return nil, err
	}

	return b.Bytes(), nil
}

func (a *Agent) createURLFromMetric(m *model.Metrics) string {
	var url string
	switch m.MType {
	case model.Counter:
		url = fmt.Sprintf("http://%s/update/%s/%s/%d", a.cfg.ServerAddress, m.MType, m.ID, *m.Delta)
	case model.Gauge:
		url = fmt.Sprintf("http://%s/update/%s/%s/%.2f", a.cfg.ServerAddress, m.MType, m.ID, *m.Value)
	default:
	}

	return url
}

func calcNewRandomValue() float64 {
	rawVal := rand.Float64() * float64(rand.Int31n(100))
	return math.Round(rawVal*100) / 100
}
