package sidecar

import (
	"strings"
)

const (
	ProviderOllama = "ollama"

	defaultOllamaURL   = "http://localhost:11434"
	defaultOllamaModel = "llama3.1:8b"
)

type Config struct {
	Provider string `yaml:"provider"`
	Model    string `yaml:"model"`
	URL      string `yaml:"url"`
}

func (c *Config) Enabled() bool {
	if c == nil {
		return false
	}
	p := strings.TrimSpace(c.Provider)
	return strings.EqualFold(p, ProviderOllama)
}

func (c *Config) withDefaults() {
	if c.URL == "" {
		c.URL = defaultOllamaURL
	}
	if c.Model == "" {
		c.Model = defaultOllamaModel
	}
}
