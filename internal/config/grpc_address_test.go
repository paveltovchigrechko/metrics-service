package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// grpcAddressCases are shared by the agent and the server: both read
// GRPC_ADDRESS, -g and grpc_address with the same priority.
func grpcAddressCases(t *testing.T) []struct {
	name string
	args []string
	env  map[string]string
	want string
} {
	t.Helper()

	filePath := writeConfig(t, `{"grpc_address": " file:3200 "}`)

	return []struct {
		name string
		args []string
		env  map[string]string
		want string
	}{
		{name: "empty by default", want: ""},
		{name: "-g flag", args: []string{"-g", "flag:3200"}, want: "flag:3200"},
		{name: "-g flag is trimmed", args: []string{"-g", " flag:3200 "}, want: "flag:3200"},
		{name: "environment variable", env: map[string]string{"GRPC_ADDRESS": "env:3200"}, want: "env:3200"},
		{name: "environment beats the flag", args: []string{"-g", "flag:3200"}, env: map[string]string{"GRPC_ADDRESS": "env:3200"}, want: "env:3200"},
		{name: "config file", args: []string{"-c", filePath}, want: "file:3200"},
		{name: "flag beats the config file", args: []string{"-c", filePath, "-g", "flag:3200"}, want: "flag:3200"},
		{name: "environment beats the config file", args: []string{"-c", filePath}, env: map[string]string{"GRPC_ADDRESS": "env:3200"}, want: "env:3200"},
		{name: "empty flag beats the config file", args: []string{"-c", filePath, "-g="}, want: ""},
	}
}

func TestSetServerConfig_GRPCAddress(t *testing.T) {
	for _, tc := range grpcAddressCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			cfg, err := SetServerConfig(tc.args)
			require.NoError(t, err)

			assert.Equal(t, tc.want, cfg.GRPCAddress)
		})
	}
}

func TestSetAgentConfig_GRPCAddress(t *testing.T) {
	for _, tc := range grpcAddressCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			cfg, err := SetAgentConfig(tc.args)
			require.NoError(t, err)

			assert.Equal(t, tc.want, cfg.GRPCAddress)
		})
	}
}

func TestGRPCAddress_DoesNotAffectHTTPAddress(t *testing.T) {
	clearConfigEnv(t)

	server, err := SetServerConfig([]string{"-g", ":3200"})
	require.NoError(t, err)
	agent, err := SetAgentConfig([]string{"-g", "localhost:3200"})
	require.NoError(t, err)

	assert.Equal(t, ":3200", server.GRPCAddress)
	assert.Equal(t, "localhost:8080", server.ServerAddress)
	assert.Equal(t, "localhost:3200", agent.GRPCAddress)
	assert.Equal(t, "localhost:8080", agent.ServerAddress)
}

func TestCreateFlagConfig_GRPCAddress(t *testing.T) {
	t.Run("server", func(t *testing.T) {
		cfg, explicit, _, err := createServerFlagConfig([]string{"-g", ":3200"})

		require.NoError(t, err)
		assert.Equal(t, ":3200", cfg.GRPCAddress)
		assert.True(t, explicit[grpcAddressFlag])
	})

	t.Run("agent", func(t *testing.T) {
		cfg, explicit, _, err := createAgentFlagConfig([]string{"-g", "localhost:3200"})

		require.NoError(t, err)
		assert.Equal(t, "localhost:3200", cfg.GRPCAddress)
		assert.True(t, explicit[grpcAddressFlag])
	})

	t.Run("not passed", func(t *testing.T) {
		_, explicit, _, err := createServerFlagConfig(nil)

		require.NoError(t, err)
		assert.False(t, explicit[grpcAddressFlag])
	})
}

func TestParseEnvConfig_GRPCAddress(t *testing.T) {
	t.Run("server set", func(t *testing.T) {
		clearConfigEnv(t)
		t.Setenv("GRPC_ADDRESS", ":3200")

		envCfg, err := parseEnvServerConfig()
		require.NoError(t, err)
		require.NotNil(t, envCfg.GRPCAddress)
		assert.Equal(t, ":3200", *envCfg.GRPCAddress)
	})

	t.Run("server unset", func(t *testing.T) {
		clearConfigEnv(t)

		envCfg, err := parseEnvServerConfig()
		require.NoError(t, err)
		assert.Nil(t, envCfg.GRPCAddress)
	})

	t.Run("agent set", func(t *testing.T) {
		clearConfigEnv(t)
		t.Setenv("GRPC_ADDRESS", "localhost:3200")

		envCfg, err := createAgentEnvConfig()
		require.NoError(t, err)
		require.NotNil(t, envCfg.GRPCAddress)
		assert.Equal(t, "localhost:3200", *envCfg.GRPCAddress)
	})

	t.Run("agent unset", func(t *testing.T) {
		clearConfigEnv(t)

		envCfg, err := createAgentEnvConfig()
		require.NoError(t, err)
		assert.Nil(t, envCfg.GRPCAddress)
	})
}
