package config

import (
	"errors"
	"flag"
	"strings"
	"time"

	"github.com/caarlos0/env/v6"
)

type AgentConfig struct {
	ServerAddress  string
	ReportInterval time.Duration
	PollInterval   time.Duration
	Key            string
	RateLimit      int
	CryptoKey      string // Path to the PEM file with the server public key. Empty disables encryption.
	GRPCAddress    string // Address of the server gRPC endpoint. If set, metrics are sent over gRPC instead of HTTP.
}

type envAgentConfig struct {
	ServerAddress  *string `env:"ADDRESS"`
	ReportInterval *int    `env:"REPORT_INTERVAL"`
	PollInterval   *int    `env:"POLL_INTERVAL"`
	Key            *string `env:"KEY"`
	RateLimit      *int    `env:"RATE_LIMIT"`
	CryptoKey      *string `env:"CRYPTO_KEY"`
	GRPCAddress    *string `env:"GRPC_ADDRESS"`
	Config         *string `env:"CONFIG"`
}

const (
	servAddressFlag    = "a"
	reportIntervalFlag = "r"
	pollIntervalFlag   = "p"
	keyFlag            = "k"
	rateLimitFlag      = "l"
	cryptoKeyFlag      = "crypto-key"
	grpcAddressFlag    = "g"

	defaultServerAddress  = "localhost:8080"
	defaultReportInterval = 10
	defaultPollInterval   = 2
	defaultKey            = ""
	defaultRateLimit      = 2
)

var (
	errIncorrectInterval = errors.New("interval must be positive")
	errRateLimitNegative = errors.New("rate limit must be positive")
)

// SetAgentConfig returns the agent configuration for args.
// The file path comes from -c/-config or CONFIG, and CONFIG wins when both are set.
func SetAgentConfig(args []string) (*AgentConfig, error) {
	envCfg, err := createAgentEnvConfig()
	if err != nil {
		return nil, err
	}

	flagCfg, explicit, flagPath, err := createAgentFlagConfig(args)
	if err != nil {
		return nil, err
	}

	var fileCfg fileAgentConfig
	if err := loadFileConfig(configFilePath(flagPath, envCfg.Config), &fileCfg); err != nil {
		return nil, err
	}
	if err := applyAgentFileConfig(flagCfg, &fileCfg, explicit); err != nil {
		return nil, err
	}

	cfg := mergeAgentConfigs(envCfg, flagCfg)

	if err := validateIntervals(cfg.PollInterval, cfg.ReportInterval); err != nil {
		return nil, err
	}

	if cfg.RateLimit <= 0 {
		return nil, errRateLimitNegative
	}

	return cfg, nil
}

func mergeAgentConfigs(envCfg *envAgentConfig, flagCfg *AgentConfig) *AgentConfig {
	// Set server address
	if envCfg.ServerAddress != nil {
		flagCfg.ServerAddress = *envCfg.ServerAddress
	}

	// Set report interval
	if envCfg.ReportInterval != nil {
		reportInterval := time.Duration(*envCfg.ReportInterval) * time.Second
		flagCfg.ReportInterval = reportInterval
	}

	// Set poll interval
	if envCfg.PollInterval != nil {
		pollInterval := time.Duration(*envCfg.PollInterval) * time.Second
		flagCfg.PollInterval = pollInterval
	}

	// Set key
	if envCfg.Key != nil {
		flagCfg.Key = *envCfg.Key
	}

	// set rate
	if envCfg.RateLimit != nil {
		flagCfg.RateLimit = *envCfg.RateLimit
	}

	// Set crypto key path
	if envCfg.CryptoKey != nil {
		flagCfg.CryptoKey = strings.TrimSpace(*envCfg.CryptoKey)
	}

	// Set gRPC address
	if envCfg.GRPCAddress != nil {
		flagCfg.GRPCAddress = strings.TrimSpace(*envCfg.GRPCAddress)
	}

	return flagCfg
}

// createAgentFlagConfig parses args into an AgentConfig. explicit contains the
// names of flags present on the command line, and configPath is the -c/-config
// value. Parsed values are not validated.
func createAgentFlagConfig(args []string) (cfg *AgentConfig, explicit map[string]bool, configPath string, err error) {
	fs := flag.NewFlagSet("agent", flag.ContinueOnError)
	address := fs.String(servAddressFlag, defaultServerAddress, "Metrics server HTTP address")
	reportSeconds := fs.Int(reportIntervalFlag, defaultReportInterval, "Metrics report frequency (seconds)")
	pollSeconds := fs.Int(pollIntervalFlag, defaultPollInterval, "Metrics update frequency (seconds)")
	key := fs.String(keyFlag, defaultKey, "Encrypting key")
	rateLimit := fs.Int(rateLimitFlag, defaultRateLimit, "Number of concurrent requests")
	cryptoKey := fs.String(cryptoKeyFlag, "", "Path to the PEM file with the server public key to encrypt metrics")
	grpcAddress := fs.String(grpcAddressFlag, "", "Server gRPC address; if set, metrics are sent over gRPC instead of HTTP")
	configPathFlag := fs.String(configFlagShort, "", "Path to the JSON configuration file")
	fs.StringVar(configPathFlag, configFlagLong, "", "Path to the JSON configuration file")

	if err := fs.Parse(args); err != nil {
		return nil, nil, "", err
	}

	explicit = map[string]bool{}
	fs.Visit(func(f *flag.Flag) {
		explicit[f.Name] = true
	})

	reportInterval := time.Duration(*reportSeconds) * time.Second
	pollInterval := time.Duration(*pollSeconds) * time.Second

	return &AgentConfig{
		ServerAddress:  *address,
		ReportInterval: reportInterval,
		PollInterval:   pollInterval,
		Key:            *key,
		RateLimit:      *rateLimit,
		CryptoKey:      strings.TrimSpace(*cryptoKey),
		GRPCAddress:    strings.TrimSpace(*grpcAddress),
	}, explicit, strings.TrimSpace(*configPathFlag), nil
}

// createAgentEnvCongig parses the environment variables, validates string values for empty values, and returns envAgentConfig.
func createAgentEnvConfig() (*envAgentConfig, error) {
	envCfg := &envAgentConfig{}

	err := env.Parse(envCfg)
	if err != nil {
		return nil, err
	}

	// Treat empty string environment variables as error
	if envCfg.ServerAddress != nil && strings.Trim(*envCfg.ServerAddress, " ") == "" {
		return nil, errEmptyServerAddress
	}

	return envCfg, nil
}

func validateIntervals(rInt, pInt time.Duration) error {
	if rInt <= 0 || pInt <= 0 {
		return errIncorrectInterval
	}

	return nil
}
