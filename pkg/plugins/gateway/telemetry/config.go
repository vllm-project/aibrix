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
	"math"
	"os"
	"strconv"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/vllm-project/aibrix/pkg/constants"
	"github.com/vllm-project/aibrix/pkg/utils"
	"k8s.io/klog/v2"
)

const (
	// DefaultSampleRate is the default sampling probability for gateway-observed
	// LastGeneratedOutputTime tracking and async RequestPerformanceRecord export.
	DefaultSampleRate = 0.1
	// DefaultSinkBufferSize is the default bounded channel capacity for the
	// non-blocking async JSONL record sink.
	DefaultSinkBufferSize = 4096
)

// Config controls the opt-in strategy-independent performance telemetry collector.
type Config struct {
	Enabled bool
	// SampleRate in [0.0, 1.0] controls the fraction of requests that perform
	// steady-state gateway-observed LastGeneratedOutputTime scanning (when
	// engine_native metrics are not active or PairedValidationMode is true) and
	// emit sampled RequestPerformanceRecord entries to Sink / SinkPath.
	// LoadConfigFromEnv and DefaultConfig default this to DefaultSampleRate (0.1);
	// an explicit 0.0 disables sampled TPOT tracking and sink export while
	// keeping 100% unsampled Prometheus metrics. Programmatic callers should
	// start from DefaultConfig() unless intentionally setting SampleRate=0.
	SampleRate float64
	// PairedValidationMode forces gateway-observed TTFT/TPOT tracking and
	// emission alongside engine-native metrics on sampled requests for live
	// paired MAPE validation.
	PairedValidationMode bool
	// SinkPath configures an optional JSONL output target ("stdout", "stderr",
	// or a filesystem path) when Sink is nil. Empty disables the async sink.
	SinkPath string
	// SinkBufferSize sets the bounded channel capacity for the async sink opened
	// from SinkPath. Non-positive values fall back to DefaultSinkBufferSize.
	SinkBufferSize int
	// Sink injects a custom non-blocking PerformanceRecordSink (takes precedence
	// over SinkPath). The caller owns closing an injected Sink.
	Sink PerformanceRecordSink
	// Registerer defaults to prometheus.DefaultRegisterer when nil.
	Registerer prometheus.Registerer
}

// DefaultConfig returns a Config populated with production defaults (disabled,
// DefaultSampleRate, DefaultSinkBufferSize).
func DefaultConfig() Config {
	return Config{
		Enabled:        false,
		SampleRate:     DefaultSampleRate,
		SinkBufferSize: DefaultSinkBufferSize,
	}
}

// LoadConfigFromEnv reads performance collector settings from gateway
// environment variables, defaulting to disabled.
func LoadConfigFromEnv() Config {
	cfg := DefaultConfig()
	cfg.Enabled = utils.LoadEnvBool(constants.EnvPerfCollectorEnabled, false)
	cfg.SampleRate = loadEnvUnitFloat(constants.EnvPerfCollectorSampleRate, DefaultSampleRate)
	cfg.PairedValidationMode = utils.LoadEnvBool(constants.EnvPerfCollectorPairedValidation, false)
	cfg.SinkPath = strings.TrimSpace(os.Getenv(constants.EnvPerfCollectorSinkPath))
	cfg.SinkBufferSize = utils.LoadEnvInt(constants.EnvPerfCollectorSinkBufferSize, DefaultSinkBufferSize)
	return cfg
}

// loadEnvUnitFloat parses an environment variable in [0.0, 1.0], allowing 0.0
// as an explicit off switch and falling back to defaultValue on invalid input.
func loadEnvUnitFloat(key string, defaultValue float64) float64 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return defaultValue
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 1 {
		klog.Warningf("invalid %s: %s (expected float in [0, 1]), falling back to default: %g", key, raw, defaultValue)
		return defaultValue
	}
	klog.Infof("set %s: %g", key, v)
	return v
}

func (c Config) normalize() Config {
	if math.IsNaN(c.SampleRate) || math.IsInf(c.SampleRate, 0) || c.SampleRate < 0 || c.SampleRate > 1 {
		c.SampleRate = DefaultSampleRate
	}
	if c.SinkBufferSize <= 0 {
		c.SinkBufferSize = DefaultSinkBufferSize
	}
	c.SinkPath = strings.TrimSpace(c.SinkPath)
	if c.Registerer == nil {
		c.Registerer = prometheus.DefaultRegisterer
	}
	return c
}
