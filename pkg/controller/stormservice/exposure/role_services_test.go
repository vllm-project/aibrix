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

package exposure

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	orchestrationv1alpha1 "github.com/vllm-project/aibrix/api/orchestration/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/controller/constants"
)

const testStormServiceName = "qwen2-5-omni-stages"

func newStormService(name, annotation string, roleNames ...string) *orchestrationv1alpha1.StormService {
	roles := make([]orchestrationv1alpha1.RoleSpec, 0, len(roleNames))
	for _, roleName := range roleNames {
		roles = append(roles, orchestrationv1alpha1.RoleSpec{Name: roleName})
	}
	var annotations map[string]string
	if annotation != "" {
		annotations = map[string]string{constants.RoleServicesAnnotationKey: annotation}
	}
	return &orchestrationv1alpha1.StormService{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Annotations: annotations,
		},
		Spec: orchestrationv1alpha1.StormServiceSpec{
			Template: orchestrationv1alpha1.RoleSetTemplateSpec{
				Spec: &orchestrationv1alpha1.RoleSetSpec{Roles: roles},
			},
		},
	}
}

func TestParse(t *testing.T) {
	validAnnotation := `[
		{"role": "thinker", "name": "master", "port": 26000, "publishNotReadyAddresses": true},
		{"role": "thinker", "name": "http", "port": 8000, "targetPort": "http"},
		{"role": "talker", "port": 9000, "targetPort": 9000}
	]`
	validEntries := []RoleService{
		{Role: "thinker", Name: "master", Port: 26000, PublishNotReadyAddresses: true},
		{Role: "thinker", Name: "http", Port: 8000, TargetPort: ptr.To(intstr.FromString("http"))},
		{Role: "talker", Port: 9000, TargetPort: ptr.To(intstr.FromInt32(9000))},
	}

	tests := []struct {
		name    string
		ss      *orchestrationv1alpha1.StormService
		want    []RoleService
		wantErr string
	}{
		{
			name: "missing annotation means no role services",
			ss:   newStormService(testStormServiceName, "", "thinker", "talker"),
		},
		{
			name: "empty annotation means no role services",
			ss:   newStormService(testStormServiceName, "  \n", "thinker", "talker"),
		},
		{
			name: "empty array means no role services",
			ss:   newStormService(testStormServiceName, "[]", "thinker", "talker"),
			want: []RoleService{},
		},
		{
			name: "valid entries",
			ss:   newStormService(testStormServiceName, validAnnotation, "thinker", "talker"),
			want: validEntries,
		},
		{
			name:    "null instead of an array is rejected",
			ss:      newStormService(testStormServiceName, "null", "thinker"),
			wantErr: "must be a JSON array",
		},
		{
			name:    "unknown field is rejected",
			ss:      newStormService(testStormServiceName, `[{"role": "thinker", "port": 8000, "gateway": true}]`, "thinker"),
			wantErr: "unknown field",
		},
		{
			name:    "object instead of array is rejected",
			ss:      newStormService(testStormServiceName, `{"role": "thinker", "port": 8000}`, "thinker"),
			wantErr: "not a valid JSON array",
		},
		{
			name:    "malformed JSON is rejected",
			ss:      newStormService(testStormServiceName, `[{"role":`, "thinker"),
			wantErr: "not a valid JSON array",
		},
		{
			name:    "trailing JSON value is rejected",
			ss:      newStormService(testStormServiceName, `[{"role": "thinker", "port": 8000}] []`, "thinker"),
			wantErr: "single JSON array",
		},
		{
			name:    "missing role is rejected",
			ss:      newStormService(testStormServiceName, `[{"port": 8000}]`, "thinker"),
			wantErr: "role is required",
		},
		{
			name:    "unknown role is rejected",
			ss:      newStormService(testStormServiceName, `[{"role": "worker", "port": 8000}]`, "thinker"),
			wantErr: `role "worker" is not declared`,
		},
		{
			name: "role template without spec rejects every role",
			ss: &orchestrationv1alpha1.StormService{
				ObjectMeta: metav1.ObjectMeta{
					Name:        testStormServiceName,
					Annotations: map[string]string{constants.RoleServicesAnnotationKey: `[{"role": "thinker", "port": 8000}]`},
				},
			},
			wantErr: `role "thinker" is not declared`,
		},
		{
			name:    "port below range is rejected",
			ss:      newStormService(testStormServiceName, `[{"role": "thinker", "port": 0}]`, "thinker"),
			wantErr: "out of range",
		},
		{
			name:    "port above range is rejected",
			ss:      newStormService(testStormServiceName, `[{"role": "thinker", "port": 65536}]`, "thinker"),
			wantErr: "out of range",
		},
		{
			name:    "invalid name is rejected",
			ss:      newStormService(testStormServiceName, `[{"role": "thinker", "name": "HTTP", "port": 8000}]`, "thinker"),
			wantErr: "not a valid DNS label",
		},
		{
			name:    "invalid targetPort number is rejected",
			ss:      newStormService(testStormServiceName, `[{"role": "thinker", "port": 8000, "targetPort": 0}]`, "thinker"),
			wantErr: "out of range",
		},
		{
			name:    "invalid targetPort name is rejected",
			ss:      newStormService(testStormServiceName, `[{"role": "thinker", "port": 8000, "targetPort": "HTTP"}]`, "thinker"),
			wantErr: "not a valid port name",
		},
		{
			name: "duplicate role and name is rejected",
			ss: newStormService(testStormServiceName,
				`[{"role": "thinker", "name": "http", "port": 8000}, {"role": "thinker", "name": "http", "port": 9000}]`,
				"thinker"),
			wantErr: "collides with entry 0",
		},
		{
			name: "duplicate role without name is rejected",
			ss: newStormService(testStormServiceName,
				`[{"role": "thinker", "port": 8000}, {"role": "thinker", "port": 9000}]`,
				"thinker"),
			wantErr: "collides with entry 0",
		},
		{
			// Both names end with the same 62 characters, so shortening folds the
			// generated Service names together even though the entries differ.
			name: "collision after shortening is rejected",
			ss: newStormService("s",
				`[{"role": "thinker", "name": "x`+strings.Repeat("r", 62)+`", "port": 8000}, {"role": "thinker", "name": "y`+strings.Repeat("r", 62)+`", "port": 9000}]`,
				"thinker"),
			wantErr: "collides with entry 0",
		},
		{
			// Appending "-a" and keeping the first character and last 62 reproduces the original name.
			name:    "shortened name collides with headless Service",
			ss:      newStormService("a"+strings.Repeat("-a", 31), `[{"role":"a","port":8000}]`, "a"),
			wantErr: "collides with the headless Service",
		},
		{
			name: "same role with different names is allowed",
			ss: newStormService(testStormServiceName,
				`[{"role": "thinker", "name": "master", "port": 26000}, {"role": "thinker", "name": "http", "port": 8000}]`,
				"thinker"),
			want: []RoleService{
				{Role: "thinker", Name: "master", Port: 26000},
				{Role: "thinker", Name: "http", Port: 8000},
			},
		},
		{
			name:    "generated Service name must be a valid DNS label",
			ss:      newStormService("3b-omni", `[{"role": "thinker", "port": 8000}]`, "thinker"),
			wantErr: "generated Service name",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Parse(tt.ss)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestParseNilStormService(t *testing.T) {
	got, err := Parse(nil)
	require.Error(t, err)
	assert.Nil(t, got)
}

func TestResolvedTargetPort(t *testing.T) {
	entry := RoleService{Role: "thinker", Port: 8000}
	assert.Equal(t, intstr.FromInt32(8000), entry.ResolvedTargetPort())

	entry.TargetPort = ptr.To(intstr.FromString("http"))
	assert.Equal(t, intstr.FromString("http"), entry.ResolvedTargetPort())
}

func TestServiceName(t *testing.T) {
	tests := []struct {
		name  string
		ss    string
		entry RoleService
		want  string
	}{
		{
			name:  "role only",
			ss:    testStormServiceName,
			entry: RoleService{Role: "thinker"},
			want:  "qwen2-5-omni-stages-thinker",
		},
		{
			name:  "role and name",
			ss:    testStormServiceName,
			entry: RoleService{Role: "thinker", Name: "http"},
			want:  "qwen2-5-omni-stages-thinker-http",
		},
		{
			name:  "exactly 63 characters is kept",
			ss:    strings.Repeat("a", 55),
			entry: RoleService{Role: "thinker"},
			want:  strings.Repeat("a", 55) + "-thinker",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ServiceName(tt.ss, tt.entry))
		})
	}
}

func TestServiceNameShortensLongNames(t *testing.T) {
	longStormService := strings.Repeat("a", 60)

	http := ServiceName(longStormService, RoleService{Role: "thinker", Name: "http"})
	master := ServiceName(longStormService, RoleService{Role: "thinker", Name: "master"})

	assert.Len(t, http, 63)
	assert.Len(t, master, 63)
	// The role/name suffix distinguishes the entries of one StormService, so it
	// must survive truncation.
	assert.True(t, strings.HasSuffix(http, "-thinker-http"))
	assert.True(t, strings.HasSuffix(master, "-thinker-master"))
	assert.NotEqual(t, http, master)
}
