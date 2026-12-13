/*
Copyright 2026 The Aibrix Team.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package telemetry

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/utils"
)

// Config controls the opt-in strategy-independent performance telemetry collector.
type Config struct {
	Enabled bool
	// Registerer defaults to prometheus.DefaultRegisterer when nil.
	Registerer prometheus.Registerer
}

func defaultConfig() Config {
	return Config{
		Enabled: false,
	}
}

// LoadConfigFromEnv reads performance collector settings from gateway
// environment variables, defaulting to disabled.
func LoadConfigFromEnv() Config {
	cfg := defaultConfig()
	cfg.Enabled = utils.LoadEnvBool(constants.EnvPerfCollectorEnabled, false)
	return cfg
}

func (c Config) normalize() Config {
	if c.Registerer == nil {
		c.Registerer = prometheus.DefaultRegisterer
	}
	return c
}
