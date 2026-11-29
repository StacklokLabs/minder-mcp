// Package config provides configuration loading for the MCP server.
package config

import (
	"errors"
	"os"
	"strconv"
	"time"
)

// DefaultSessionTimeout is the default idle timeout for stateful MCP HTTP sessions.
const DefaultSessionTimeout = 30 * time.Minute

// EnvReader is a function type for reading environment variables.
type EnvReader func(key string) string

// OSEnvReader is the default EnvReader that uses os.Getenv.
func OSEnvReader(key string) string {
	return os.Getenv(key)
}

// Config holds all configuration for the MCP server.
type Config struct {
	LogLevel string
	Minder   MinderConfig
	MCP      MCPConfig
}

// MinderConfig holds Minder-specific configuration.
type MinderConfig struct {
	AuthToken string
	Host      string
	Port      int
	Insecure  bool
}

// MCPConfig holds MCP server configuration.
type MCPConfig struct {
	Port                       int
	EndpointPath               string
	SessionTimeout             time.Duration
	DisableLocalhostProtection bool
}

// Load reads configuration from environment variables using the default OS reader.
func Load() *Config {
	return LoadWithReader(OSEnvReader)
}

// LoadWithReader reads configuration using the provided EnvReader.
func LoadWithReader(getEnv EnvReader) *Config {
	return &Config{
		LogLevel: getEnvDefault(getEnv, "LOG_LEVEL", "info"),
		Minder: MinderConfig{
			AuthToken: getEnvDefault(getEnv, "MINDER_AUTH_TOKEN", ""),
			Host:      getEnvDefault(getEnv, "MINDER_SERVER_HOST", ""),
			Port:      getEnvInt(getEnv, "MINDER_SERVER_PORT", 443),
			Insecure:  getEnvBool(getEnv, "MINDER_INSECURE", false),
		},
		MCP: MCPConfig{
			Port:                       getEnvInt(getEnv, "MCP_PORT", 8080),
			EndpointPath:               getEnvDefault(getEnv, "MCP_ENDPOINT_PATH", "/mcp"),
			SessionTimeout:             getEnvDuration(getEnv, "MCP_SESSION_TIMEOUT", DefaultSessionTimeout),
			DisableLocalhostProtection: getEnvBool(getEnv, "MCP_DISABLE_LOCALHOST_PROTECTION", false),
		},
	}
}

// Validate checks that required configuration values are set.
func (c *Config) Validate() error {
	if c.Minder.Host == "" {
		return errors.New("MINDER_SERVER_HOST is required")
	}
	return nil
}

func getEnvDefault(getEnv EnvReader, key, defaultValue string) string {
	if value := getEnv(key); value != "" {
		return value
	}
	return defaultValue
}

func getEnvInt(getEnv EnvReader, key string, defaultValue int) int {
	if value := getEnv(key); value != "" {
		if intVal, err := strconv.Atoi(value); err == nil {
			return intVal
		}
	}
	return defaultValue
}

func getEnvBool(getEnv EnvReader, key string, defaultValue bool) bool {
	if value := getEnv(key); value != "" {
		if boolVal, err := strconv.ParseBool(value); err == nil {
			return boolVal
		}
	}
	return defaultValue
}

func getEnvDuration(getEnv EnvReader, key string, defaultValue time.Duration) time.Duration {
	if value := getEnv(key); value != "" {
		if d, err := time.ParseDuration(value); err == nil && d >= 0 {
			return d
		}
	}
	return defaultValue
}
