#!/bin/sh
# Render a bundled Envoy bootstrap with request streaming enabled (yq v4).
set -eu
case "${1:-}" in
  local|standalone) config="$(dirname "$0")/$1/configs/envoy.yaml" ;;
  *) echo "Usage: $0 local|standalone" >&2; exit 1 ;;
esac

yq '
  (.static_resources.listeners[] | select(.name == "http_listener")) |= (
    .per_connection_buffer_limit_bytes = 4194304 |
    (.filter_chains[].filters[] | select(.name == "envoy.filters.network.http_connection_manager").typed_config) |= (
      .http2_protocol_options.initial_stream_window_size = 4194304 |
      (.http_filters[] | select(.name == "envoy.filters.http.ext_proc").typed_config) |= (
        .processing_mode.request_body_mode = "STREAMED" |
        .send_body_without_waiting_for_header_response = true
      )
    )
  )
' "$config"
