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

// Package exposure defines the schema of the
// stormservice.orchestration.aibrix.ai/role-services annotation and the parser
// shared by the StormService controller and ModelRouter.
//
// The annotation is declared on StormService metadata instead of the role Pod
// template so that changing a Service setting never changes the role template
// hash and therefore never rolls the role pods.
package exposure

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"

	orchestrationv1alpha1 "github.com/vllm-project/aibrix/api/orchestration/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/controller/constants"
	utils "github.com/vllm-project/aibrix/pkg/controller/util/orchestration"
)

const maxPort int32 = 65535

// RoleService is one entry of the role-services annotation. Each entry yields
// exactly one Service because PublishNotReadyAddresses and
// Gateway opt-in are Service-level settings.
type RoleService struct {
	// Role is the name of a role declared in spec.template.spec.roles.
	Role string `json:"role"`

	// Name distinguishes multiple Services exposed for the same role. It is
	// appended to the generated Service name and is optional.
	Name string `json:"name,omitempty"`

	// Port is the Service port. Required, valid range [1, 65535].
	Port int32 `json:"port"`

	// TargetPort is the port name or number on the role pods. It defaults to
	// Port when omitted.
	TargetPort *intstr.IntOrString `json:"targetPort,omitempty"`

	// PublishNotReadyAddresses puts not-ready pods behind this Service. It
	// defaults to false so that external traffic only reaches ready pods.
	PublishNotReadyAddresses bool `json:"publishNotReadyAddresses,omitempty"`

	// Gateway selects this ready-only Service as the model's HTTP backend.
	Gateway bool `json:"gateway,omitempty"`
}

// ResolvedTargetPort returns TargetPort, defaulting to Port when unset.
func (r RoleService) ResolvedTargetPort() intstr.IntOrString {
	if r.TargetPort != nil {
		return *r.TargetPort
	}
	return intstr.FromInt32(r.Port)
}

// Parse reads and validates the role-services annotation of a StormService.
//
// A missing or empty annotation returns no entries and no error. An invalid
// annotation returns an error: callers must emit a warning event and skip
// role-service reconciliation instead of failing the reconcile, so that an
// invalid declaration never blocks scaling or rollout. The annotation is
// decoded strictly, unknown fields included, so a typo is reported instead of silently ignored.
//
// Generated Service names must also be unique within one declaration, including
// after shortening, so that a collision is reported once here instead of failing
// every Service create in the callers.
func Parse(stormService *orchestrationv1alpha1.StormService) ([]RoleService, error) {
	if stormService == nil {
		return nil, fmt.Errorf("stormservice is nil")
	}
	raw, ok := stormService.Annotations[constants.RoleServicesAnnotationKey]
	if !ok || strings.TrimSpace(raw) == "" {
		return nil, nil
	}

	var entries []RoleService
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&entries); err != nil {
		return nil, fmt.Errorf("annotation %s is not a valid JSON array: %w", constants.RoleServicesAnnotationKey, err)
	}
	if entries == nil {
		// A JSON null decodes into a nil slice without an error; only an array
		// is a valid declaration, including the empty array.
		return nil, fmt.Errorf("annotation %s must be a JSON array", constants.RoleServicesAnnotationKey)
	}
	// Reject trailing content so a malformed second array is not silently
	// ignored after the entries that happened to decode.
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("annotation %s must contain a single JSON array", constants.RoleServicesAnnotationKey)
	}

	roles := declaredRoles(stormService)
	seenNames := make(map[string]int, len(entries))
	for i := range entries {
		entry := &entries[i]
		if err := validateEntry(stormService.Name, entry, roles); err != nil {
			return nil, fmt.Errorf("annotation %s entry %d: %w", constants.RoleServicesAnnotationKey, i, err)
		}
		// Comparing generated names also covers duplicate (role, name) pairs and,
		// unlike the pair itself, catches entries that shortening folds together.
		serviceName := ServiceName(stormService.Name, *entry)
		if serviceName == stormService.Name {
			return nil, fmt.Errorf("annotation %s entry %d: generated Service name %q collides with the headless Service",
				constants.RoleServicesAnnotationKey, i, serviceName)
		}
		if prev, ok := seenNames[serviceName]; ok {
			return nil, fmt.Errorf("annotation %s entry %d: generated Service name %q collides with entry %d (role %q, name %q)",
				constants.RoleServicesAnnotationKey, i, serviceName, prev, entries[prev].Role, entries[prev].Name)
		}
		seenNames[serviceName] = i
	}
	return entries, nil
}

// ServiceName returns the deterministic name of the Service generated for the
// entry in a Pooled StormService: "<stormService>-<role>" or
// "<stormService>-<role>-<name>". Names longer than 63 characters are shortened
// while keeping the role/name suffix, which is what distinguishes the entries
// of one StormService. Replica mode needs a RoleSet-scoped name and is not
// covered here.
func ServiceName(stormServiceName string, entry RoleService) string {
	name := stormServiceName + "-" + entry.Role
	if entry.Name != "" {
		name += "-" + entry.Name
	}
	return utils.Shorten(name, false, false)
}

func declaredRoles(stormService *orchestrationv1alpha1.StormService) map[string]struct{} {
	if stormService.Spec.Template.Spec == nil {
		return nil
	}
	roles := make(map[string]struct{}, len(stormService.Spec.Template.Spec.Roles))
	for i := range stormService.Spec.Template.Spec.Roles {
		roles[stormService.Spec.Template.Spec.Roles[i].Name] = struct{}{}
	}
	return roles
}

func validateEntry(stormServiceName string, entry *RoleService, roles map[string]struct{}) error {
	if entry.Role == "" {
		return fmt.Errorf("role is required")
	}
	if _, ok := roles[entry.Role]; !ok {
		return fmt.Errorf("role %q is not declared in spec.template.spec.roles", entry.Role)
	}
	if entry.Name != "" {
		if errs := validation.IsDNS1123Label(entry.Name); len(errs) > 0 {
			return fmt.Errorf("name %q is not a valid DNS label: %s", entry.Name, strings.Join(errs, "; "))
		}
	}
	if entry.Port < 1 || entry.Port > maxPort {
		return fmt.Errorf("port %d is out of range [1, %d]", entry.Port, maxPort)
	}
	if entry.TargetPort != nil {
		switch entry.TargetPort.Type {
		case intstr.Int:
			if entry.TargetPort.IntVal < 1 || entry.TargetPort.IntVal > maxPort {
				return fmt.Errorf("targetPort %d is out of range [1, %d]", entry.TargetPort.IntVal, maxPort)
			}
		case intstr.String:
			if errs := validation.IsValidPortName(entry.TargetPort.StrVal); len(errs) > 0 {
				return fmt.Errorf("targetPort %q is not a valid port name: %s",
					entry.TargetPort.StrVal, strings.Join(errs, "; "))
			}
		default:
			return fmt.Errorf("targetPort has unsupported type %d", entry.TargetPort.Type)
		}
	}
	// A name that cannot be a Service name would make every create fail, and a
	// create error is retried and blocks the rest of the reconcile. Report it as
	// an invalid declaration instead, which callers only warn about.
	if errs := validation.IsDNS1035Label(ServiceName(stormServiceName, *entry)); len(errs) > 0 {
		return fmt.Errorf("generated Service name %q is invalid: %s",
			ServiceName(stormServiceName, *entry), strings.Join(errs, "; "))
	}
	return nil
}

// SupportsRoleServices excludes rollouts where the role selector can match
// multiple RoleSets. An omitted mode preserves the legacy rolling default.
func SupportsRoleServices(ss *orchestrationv1alpha1.StormService) bool {
	return ss.Spec.ResolvedReplicas() <= 1 && ss.Spec.ResolvedMode() == orchestrationv1alpha1.StormServicePooledMode &&
		(ss.Spec.Mode != "" || ss.Spec.UpdateStrategy.Type == orchestrationv1alpha1.InPlaceUpdateStormServiceStrategyType)
}

// GatewayService validates the optional HTTP backend separately so an invalid
// Gateway selection never interrupts internal Service reconciliation.
func GatewayService(entries []RoleService) (*RoleService, error) {
	var selected *RoleService
	for i := range entries {
		if !entries[i].Gateway {
			continue
		}
		if selected != nil {
			return nil, errors.New("only one role Service can enable gateway")
		}
		if entries[i].PublishNotReadyAddresses {
			return nil, errors.New("gateway requires publishNotReadyAddresses=false")
		}
		selected = &entries[i]
	}
	return selected, nil
}
