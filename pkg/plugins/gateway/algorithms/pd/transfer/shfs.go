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

package transfer

import (
	"encoding/json"
	"fmt"

	"github.com/tidwall/gjson"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/algorithms/pd"
	"github.com/vllm-project/aibrix/pkg/types"
	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

func init() {
	Register(ConnectorTypeSHFS, func() KVTransferAgent { return &SHFSAgent{} })
}

// SHFSAgent implements KVTransferAgent for the AIBrix SHFS/KVCacheManager backend (GPU).
type SHFSAgent struct{}

func (a *SHFSAgent) Type() string { return ConnectorTypeSHFS }

// ControlledFields returns kv_transfer_params, written on both bodies.
func (a *SHFSAgent) ControlledFields() []string { return []string{"kv_transfer_params"} }

// shfsPrefillKVTransferParams is the kv_transfer_params object the prefill pod
// expects. The remote_* fields are always null: the prefill pod fills them in
// for the decode side.
//
// NIXL push mode pairs the prefill and decode requests by transfer_id since
// vLLM v0.36.0. Pull mode and older versions ignore it.
type shfsPrefillKVTransferParams struct {
	DoRemoteDecode  bool   `json:"do_remote_decode"`
	DoRemotePrefill bool   `json:"do_remote_prefill"`
	RemoteEngineID  any    `json:"remote_engine_id"`
	RemoteBlockIDs  any    `json:"remote_block_ids"`
	RemoteHost      any    `json:"remote_host"`
	RemotePort      any    `json:"remote_port"`
	TransferID      string `json:"transfer_id,omitempty"`
}

// AugmentPrefillRequest replaces kv_transfer_params with the object the prefill
// pod expects, including this dispatch's transfer_id, in a single top-level
// edit. Any client-supplied kv_transfer_params is dropped; nothing else in body
// changes.
func (a *SHFSAgent) AugmentPrefillRequest(
	routingCtx *types.RoutingContext,
	_ *v1.Pod,
	body []byte,
) ([]byte, error) {
	params, err := json.Marshal(shfsPrefillKVTransferParams{
		DoRemoteDecode: true,
		TransferID:     routingCtx.PDRequestID(),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to encode kv_transfer_params: %w", err)
	}
	return pd.NewJSONEditor(body).
		SetRaw("kv_transfer_params", params).
		Result()
}

// MergePrefillResponse copies kv_transfer_params from the prefill response into
// routingCtx.ReqBody, with remote_host set to the prefill pod IP and
// transfer_id to the id sent to the prefill pod, so the decode pod can receive
// the KV cache blocks. A response whose kv_transfer_params is missing or null
// has no KV cache to hand over and leaves the decode body unchanged.
func (a *SHFSAgent) MergePrefillResponse(
	routingCtx *types.RoutingContext,
	prefillResponse []byte,
	prefillPod *v1.Pod,
) error {
	if err := pd.ValidateJSONObject(routingCtx.ReqBody, "original request body"); err != nil {
		return err
	}

	kvTransferParams := gjson.GetBytes(prefillResponse, "kv_transfer_params")
	if !kvTransferParams.Exists() || kvTransferParams.Type == gjson.Null {
		klog.InfoS("no kv_transfer_params in prefill response (SHFS)", "request_id", routingCtx.RequestID)
		return nil
	}
	if !kvTransferParams.IsObject() {
		return fmt.Errorf("kv_transfer_params has unexpected type %s, expected object", kvTransferParams.Type.String())
	}

	// Patch the small kv_transfer_params fragment first, then splice it into the
	// (much larger) request body with a single edit.
	// The prefill response does not return the transfer_id.
	editor := pd.NewJSONEditor([]byte(kvTransferParams.Raw)).
		Set("remote_host", prefillPod.Status.PodIP)
	if transferID := routingCtx.PDRequestID(); transferID != "" {
		editor.Set("transfer_id", transferID)
	}
	params, err := editor.Result()
	if err != nil {
		return fmt.Errorf("failed to update kv_transfer_params: %w", err)
	}
	updatedReqBody, err := pd.NewJSONEditor(routingCtx.ReqBody).
		SetRaw("kv_transfer_params", params).
		Result()
	if err != nil {
		return fmt.Errorf("failed to update request body: %w", err)
	}
	routingCtx.SetReqBody(updatedReqBody)

	klog.InfoS("updated routing context with kv_transfer_params (SHFS)",
		"request_id", routingCtx.RequestID,
		"prefill_pod", prefillPod.Name,
		"prefill_host", prefillPod.Status.PodIP,
		"kv_connector_type", ConnectorTypeSHFS)
	return nil
}
