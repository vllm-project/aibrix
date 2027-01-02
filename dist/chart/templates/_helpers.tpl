{{- define "aibrix.hasMutatingWebhooks" -}}
{{- $d := dict "found" false -}}
{{- range . -}}
  {{- if eq .type "mutating" -}}
    {{- $_ := set $d "found" true -}}
  {{- end -}}
{{- end -}}
{{- $d.found -}}
{{- end -}}

{{- define "aibrix.hasValidatingWebhooks" -}}
{{- $d := dict "found" false -}}
{{- range . -}}
  {{- if eq .type "validating" -}}
    {{- $_ := set $d "found" true -}}
  {{- end -}}
{{- end -}}
{{- $d.found -}}
{{- end }}

{{/*
Renders imagePullSecrets block
*/}}
{{- define "aibrix.imagePullSecrets" -}}
{{- $secrets := .componentSecrets | default .globalSecrets -}}
{{- if $secrets -}}
imagePullSecrets:
{{- toYaml $secrets | nindent 2 }}
{{- end -}}
{{- end -}}

{{/*
Expand the name of the chart.
*/}}
{{- define "aibrix.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
We truncate at 63 chars because some Kubernetes name fields are limited to this (by the DNS naming spec).
If release name contains chart name it will be used as a full name.
*/}}
{{- define "aibrix.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "aibrix.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "aibrix.labels" -}}
helm.sh/chart: {{ include "aibrix.chart" . }}
{{ include "aibrix.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "aibrix.selectorLabels" -}}
app.kubernetes.io/name: {{ include "aibrix.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Create the name of the controller manager service account
*/}}
{{- define "aibrix.controllerManager.serviceAccountName" -}}
{{- if .Values.controllerManager.serviceAccount.create -}}
{{- .Values.controllerManager.serviceAccount.name | default (printf "%s-controller-manager" (include "aibrix.fullname" .)) -}}
{{- else -}}
{{- .Values.controllerManager.serviceAccount.name | default "default" -}}
{{- end -}}
{{- end -}}

{{/*
Create the name of the gateway plugin service account
*/}}
{{- define "aibrix.gatewayPlugin.serviceAccountName" -}}
{{- if .Values.gatewayPlugin.serviceAccount.create -}}
{{- .Values.gatewayPlugin.serviceAccount.name | default (printf "%s-gateway-plugin" (include "aibrix.fullname" .)) -}}
{{- else -}}
{{- .Values.gatewayPlugin.serviceAccount.name | default "default" -}}
{{- end -}}
{{- end -}}

{{/*
Create the name of the gpu optimizer service account
*/}}
{{- define "aibrix.gpuOptimizer.serviceAccountName" -}}
{{- if .Values.gpuOptimizer.serviceAccount.create -}}
{{- .Values.gpuOptimizer.serviceAccount.name | default (printf "%s-gpu-optimizer" (include "aibrix.fullname" .)) -}}
{{- else -}}
{{- .Values.gpuOptimizer.serviceAccount.name | default "default" -}}
{{- end -}}
{{- end -}}

{{/*
Create the name of the metadata service service account
*/}}
{{- define "aibrix.metadata.serviceAccountName" -}}
{{- if .Values.metadata.serviceAccount.create -}}
{{- .Values.metadata.serviceAccount.name | default (printf "%s-metadata-service" (include "aibrix.fullname" .)) -}}
{{- else -}}
{{- .Values.metadata.serviceAccount.name | default "default" -}}
{{- end -}}
{{- end -}}

{{- define "aibrix.gatewayPlugin.extProcBackendSettings" -}}
backendSettings:
  circuitBreaker:
    maxConnections: {{ .Values.gatewayPlugin.extProc.backendSettings.circuitBreaker.maxConnections }}
    maxParallelRequests: {{ .Values.gatewayPlugin.extProc.backendSettings.circuitBreaker.maxParallelRequests }}
    maxPendingRequests: {{ .Values.gatewayPlugin.extProc.backendSettings.circuitBreaker.maxPendingRequests }}
    maxParallelRetries: {{ .Values.gatewayPlugin.extProc.backendSettings.circuitBreaker.maxParallelRetries }}
    maxRequestsPerConnection: {{ .Values.gatewayPlugin.extProc.backendSettings.circuitBreaker.maxRequestsPerConnection }}
{{- end -}}

{{/* Typed options require a protocol selection. Keep the inference cluster's default HTTP/1.1. */}}
{{- define "aibrix.gateway.upstreamHttpOptions" -}}
typed_extension_protocol_options:
  envoy.extensions.upstreams.http.v3.HttpProtocolOptions:
    "@type": type.googleapis.com/envoy.extensions.upstreams.http.v3.HttpProtocolOptions
    common_http_protocol_options:
      idle_timeout: {{ . | quote }}
    explicit_http_config:
      http_protocol_options: {}
{{- end -}}

{{- define "aibrix.gateway.routeConfigurationPatch" -}}
{{- $namespace := .root.Release.Namespace -}}
{{- $fullname := include "aibrix.fullname" .root -}}
{{- $routeConfigName := printf "%s/%s-eg/%s" $namespace $fullname .listenerName -}}
{{- $timeout := .root.Values.gateway.envoyPatchPolicy.route.timeout -}}
{{- $idleTimeout := .root.Values.gateway.envoyPatchPolicy.route.idleTimeout -}}
- type: type.googleapis.com/envoy.config.route.v3.RouteConfiguration
  name: {{ $routeConfigName }}
  operation:
    op: add
    path: "/virtual_hosts/0/routes/0"
    value:
      name: original_route
      match:
        prefix: "/"
        headers:
          - name: "routing-strategy"
            string_match:
              safe_regex:
                regex: ".*"
      route:
        cluster: original_destination_cluster
        timeout: {{ $timeout }}
        idle_timeout: {{ $idleTimeout }}
      typed_per_filter_config:
        "envoy.filters.http.ext_proc/envoyextensionpolicy/{{ $namespace }}/{{ $fullname }}-gateway-plugins-extension-policy/extproc/0":
          "@type": "type.googleapis.com/envoy.config.route.v3.FilterConfig"
          config: {}
- type: type.googleapis.com/envoy.config.route.v3.RouteConfiguration
  name: {{ $routeConfigName }}
  operation:
    op: add
    path: "/virtual_hosts/0/routes/0"
    value:
      name: original_route_videos
      match:
        safe_regex:
          regex: "^/v1/videos(/[^/]+)?$"
        headers:
          - name: "routing-strategy"
            string_match:
              safe_regex:
                regex: ".*"
      route:
        cluster: original_destination_cluster
        timeout: {{ $timeout }}
        idle_timeout: {{ $idleTimeout }}
      typed_per_filter_config:
        "envoy.filters.http.ext_proc/envoyextensionpolicy/{{ $namespace }}/{{ $fullname }}-gateway-plugins-videos-extension-policy/extproc/0":
          "@type": "type.googleapis.com/envoy.config.route.v3.FilterConfig"
          config: {}
- type: type.googleapis.com/envoy.config.route.v3.RouteConfiguration
  name: {{ $routeConfigName }}
  operation:
    op: add
    path: "/virtual_hosts/0/routes/0"
    value:
      name: original_route_videos_streaming
      match:
        safe_regex:
          regex: "^/v1/videos/sync$|^/v1/videos/[^/]+/content$"
        headers:
          - name: "routing-strategy"
            string_match:
              safe_regex:
                regex: ".*"
      route:
        cluster: original_destination_cluster
        timeout: {{ $timeout }}
        idle_timeout: {{ $idleTimeout }}
      typed_per_filter_config:
        "envoy.filters.http.ext_proc/envoyextensionpolicy/{{ $namespace }}/{{ $fullname }}-gateway-plugins-videos-streaming-extension-policy/extproc/0":
          "@type": "type.googleapis.com/envoy.config.route.v3.FilterConfig"
          config: {}
{{- end -}}

{{- define "aibrix.validateValues" -}}
{{- range $component := list "controllerManager" "gatewayPlugin" }}
{{- $envs := (index $.Values $component).container.envs | default dict }}
{{- if hasKey $envs "AIBRIX_GATEWAY_NAMESPACE" }}
{{- fail "AIBRIX_GATEWAY_NAMESPACE is managed by the chart; select the installation namespace with --namespace instead of overriding component envs." }}
{{- end }}
{{- if hasKey $envs "AIBRIX_GATEWAY_NAME" }}
{{- fail "AIBRIX_GATEWAY_NAME is managed by the chart; select the Gateway name through the release name, nameOverride or fullnameOverride instead of overriding component envs." }}
{{- end }}
{{- end }}
{{- if and .Values.gateway.enable .Values.gateway.envoyAsSideCar -}}
{{- fail "gateway.enable and gateway.envoyAsSideCar are mutually exclusive and cannot both be true." -}}
{{- end -}}

{{- if and .Values.gateway.enable (not .Values.gateway.envoyAsSideCar) -}}
{{- $httpEnabled := dig "http" "enabled" false .Values.gateway -}}
{{- $tlsEnabled := dig "tls" "enabled" false .Values.gateway -}}
{{- $tlsAutoGenerate := dig "tls" "autoGenerate" false .Values.gateway -}}
{{- $tlsHostname := dig "tls" "hostname" "" .Values.gateway -}}
{{- $tlsSecretName := dig "tls" "secretName" "" .Values.gateway -}}
{{- if and (not $httpEnabled) (not $tlsEnabled) -}}
{{- fail "at least one of gateway.http.enabled or gateway.tls.enabled must be true when gateway.enable=true and gateway.envoyAsSideCar=false." -}}
{{- end -}}
{{- if and $tlsEnabled (empty (trim $tlsSecretName)) -}}
{{- fail "gateway.tls.secretName is required when gateway.tls.enabled=true." -}}
{{- end -}}
{{- if and $tlsEnabled $tlsAutoGenerate (empty (trim $tlsHostname)) -}}
{{- fail "gateway.tls.hostname is required when gateway.tls.autoGenerate=true." -}}
{{- end -}}
{{- $service := dig "envoyProxy" "service" (dict) .Values.gateway -}}
{{- $nodePorts := get $service "nodePorts" | default (dict) -}}
{{- if $nodePorts -}}
{{- if ne (get $service "type") "NodePort" -}}
{{- fail "gateway.envoyProxy.service.nodePorts requires service.type=NodePort." -}}
{{- end -}}
{{- if get $service "patch" -}}
{{- fail "gateway.envoyProxy.service.nodePorts and service.patch are mutually exclusive." -}}
{{- end -}}
{{- if and $httpEnabled $tlsEnabled (get $nodePorts "http") (get $nodePorts "https") (eq (int $nodePorts.http) (int $nodePorts.https)) -}}
{{- fail "gateway.envoyProxy.service.nodePorts.http and https must differ when both listeners are enabled." -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- $builtInRedisEnabled := dig "redis" "enabled" true .Values.metadata -}}
{{- $sharedEnablePassword := dig "redis" "enablePassword" false .Values.metadata -}}
{{- $sharedPassword := dig "redis" "password" "" .Values.metadata -}}
{{- $gatewaySentinel := dig "dependencies" "redis" "sentinel" dict .Values.gatewayPlugin -}}
{{- $gatewaySentinelEnabled := dig "enabled" false $gatewaySentinel -}}
{{- $gatewayEnvs := default dict .Values.gatewayPlugin.container.envs -}}
{{- $managedRedisEnvs := list "REDIS_SENTINEL_ENABLED" "REDIS_SENTINEL_MASTER_NAME" "REDIS_SENTINEL_ADDRESSES" "REDIS_SENTINEL_USERNAME" "REDIS_SENTINEL_PASSWORD" -}}
{{- if $gatewaySentinelEnabled -}}
  {{- $managedRedisEnvs = append $managedRedisEnvs "REDIS_PASSWORD" -}}
{{- end -}}
{{- range $key := $managedRedisEnvs -}}
  {{- if hasKey $gatewayEnvs $key -}}
    {{- fail (printf "%s is managed by gatewayPlugin.dependencies.redis; do not set it in gatewayPlugin.container.envs." $key) -}}
  {{- end -}}
{{- end -}}

{{- if $gatewaySentinelEnabled -}}
{{- if and (not (dig "authEnabled" true $gatewaySentinel)) (or (dig "username" "" $gatewaySentinel) (dig "password" "" $gatewaySentinel)) -}}
{{- fail "gatewayPlugin.dependencies.redis.sentinel.authEnabled=false requires empty Sentinel username and password." -}}
{{- end -}}
{{- if $builtInRedisEnabled -}}
{{- fail "gatewayPlugin.dependencies.redis.sentinel.enabled=true requires metadata.redis.enabled=false." -}}
{{- end -}}
{{- if empty (trim (dig "masterName" "" $gatewaySentinel)) -}}
{{- fail "gatewayPlugin.dependencies.redis.sentinel.masterName is required when Sentinel is enabled." -}}
{{- end -}}
{{- if empty (dig "addresses" list $gatewaySentinel) -}}
{{- fail "gatewayPlugin.dependencies.redis.sentinel.addresses is required when Sentinel is enabled." -}}
{{- end -}}
{{- range $address := $gatewaySentinel.addresses -}}
{{- if not (regexMatch "^([^[:space:]:,]+|\\[[^[:space:]]+\\]):[0-9]+$" $address) -}}
{{- fail "gatewayPlugin.dependencies.redis.sentinel.addresses must contain host:port addresses." -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- /* Shared Redis password must be non-empty when enablePassword is true */ -}}
{{- if and $sharedEnablePassword (empty (trim $sharedPassword)) -}}
{{- fail "metadata.redis.enablePassword=true requires a non-empty metadata.redis.password." -}}
{{- end -}}

{{- /* When builtIn Redis is disabled, all components must declare an external Redis host */ -}}
{{- if not $builtInRedisEnabled -}}
{{- $missingHosts := list -}}
{{- if empty (trim (dig "service" "redis" "host" "" .Values.metadata)) -}}
  {{- $missingHosts = append $missingHosts "metadata.service.redis.host" -}}
{{- end -}}
{{- if and (not $gatewaySentinelEnabled) (empty (trim (dig "dependencies" "redis" "host" "" .Values.gatewayPlugin))) -}}
  {{- $missingHosts = append $missingHosts "gatewayPlugin.dependencies.redis.host" -}}
{{- end -}}
{{- if empty (trim (dig "dependencies" "redis" "host" "" .Values.gpuOptimizer)) -}}
  {{- $missingHosts = append $missingHosts "gpuOptimizer.dependencies.redis.host" -}}
{{- end -}}

{{- if gt (len $missingHosts) 0 -}}
{{- fail (printf "metadata.redis.enabled=false requires non-empty values for %s." (join ", " $missingHosts)) -}}
{{- end -}}
{{- end -}}

{{- /*
  Prevent the use of component-specific Redis passwords when the shared builtIn Redis is enabled.
  This OR block checks whether any custom password is set across the three components.
*/ -}}
{{- if and $builtInRedisEnabled (or
  (dig "service" "redis" "password" "" .Values.metadata)
  (dig "dependencies" "redis" "password" "" .Values.gatewayPlugin)
  (dig "dependencies" "redis" "password" "" .Values.gpuOptimizer)) -}}
{{- fail "built-in Redis does not support component-specific passwords; use metadata.redis.enablePassword/password for shared built-in Redis auth or disable built-in Redis for external Redis passwords." -}}
{{- end -}}

{{- if and
  (dig "auth" "bearerToken" "" .Values.gatewayPlugin)
  (hasKey (dig "container" "envs" dict .Values.gatewayPlugin) "AIBRIX_AUTH_BEARER_TOKEN") -}}
{{- fail "gatewayPlugin.auth.bearerToken and gatewayPlugin.container.envs.AIBRIX_AUTH_BEARER_TOKEN are mutually exclusive; configure the gateway API key in only one place." -}}
{{- end -}}

{{- end -}}

{{/*
Return whether the shared Redis password config is enabled.
*/}}
{{- define "aibrix.redis.sharedHasPassword" -}}
{{- if or (dig "redis" "enablePassword" false .Values.metadata) (dig "redis" "password" "" .Values.metadata) -}}true{{- end -}}
{{- end -}}

{{/*
Return whether a component Redis connection should use password auth.
Supported components: metadataService, gatewayPlugin, gpuOptimizer.
*/}}
{{- define "aibrix.redis.connectionHasPassword" -}}
{{- $sharedEnabled := dig "redis" "enablePassword" false .Values.metadata -}}
{{- $sharedPassword := dig "redis" "password" "" .Values.metadata -}}

{{- $componentPassword := "" -}}
{{- if eq .component "metadataService" -}}
  {{- $componentPassword = dig "service" "redis" "password" "" .Values.metadata -}}
{{- else if eq .component "gatewayPlugin" -}}
  {{- $componentPassword = dig "dependencies" "redis" "password" "" .Values.gatewayPlugin -}}
{{- else if eq .component "gpuOptimizer" -}}
  {{- $componentPassword = dig "dependencies" "redis" "password" "" .Values.gpuOptimizer -}}
{{- end -}}

{{- if or $sharedEnabled $sharedPassword $componentPassword -}}true{{- end -}}
{{- end -}}

{{/*
Return whether the Redis Secret should be rendered.
*/}}
{{- define "aibrix.redis.anyPasswordsConfigured" -}}
{{- if or
  (include "aibrix.redis.sharedHasPassword" .)
  (include "aibrix.redis.connectionHasPassword" (dict "Values" .Values "component" "metadataService"))
  (include "aibrix.redis.connectionHasPassword" (dict "Values" .Values "component" "gatewayPlugin"))
  (dig "dependencies" "redis" "sentinel" "password" "" .Values.gatewayPlugin)
  (include "aibrix.redis.connectionHasPassword" (dict "Values" .Values "component" "gpuOptimizer")) -}}true{{- end -}}
{{- end -}}

{{/*
Use the same Redis environment for Sentinel discovery in the init and gateway containers.
*/}}
{{- define "aibrix.gateway.redisSentinelEnv" -}}
{{- $sentinel := .Values.gatewayPlugin.dependencies.redis.sentinel -}}
{{- $hasRedisPassword := include "aibrix.redis.connectionHasPassword" (dict "Values" .Values "component" "gatewayPlugin") -}}
- name: REDIS_SENTINEL_ENABLED
  value: "true"
- name: REDIS_SENTINEL_MASTER_NAME
  value: {{ $sentinel.masterName | trim | quote }}
- name: REDIS_SENTINEL_ADDRESSES
  value: {{ join "," $sentinel.addresses | quote }}
{{- if and $sentinel.authEnabled $sentinel.username }}
- name: REDIS_SENTINEL_USERNAME
  value: {{ $sentinel.username | quote }}
{{- end }}
{{- if and $sentinel.authEnabled (or $sentinel.password $hasRedisPassword) }}
- name: REDIS_SENTINEL_PASSWORD
  valueFrom:
    secretKeyRef:
      name: {{ include "aibrix.fullname" . }}-redis
      {{- if $sentinel.password }}
      key: gateway-plugin-redis-sentinel-password
      {{- else }}
      key: {{ include "aibrix.redis.connectionPasswordKey" (dict "component" "gatewayPlugin") }}
      {{- end }}
{{- end }}
{{- if $hasRedisPassword }}
- name: REDIS_PASSWORD
  valueFrom:
    secretKeyRef:
      name: {{ include "aibrix.fullname" . }}-redis
      key: {{ include "aibrix.redis.connectionPasswordKey" (dict "component" "gatewayPlugin") }}
{{- end }}
{{- end -}}

{{/*
Return the Redis password Secret key name for a component.
*/}}
{{- define "aibrix.redis.connectionPasswordKey" -}}
{{- if eq .component "metadataService" -}}metadata-service-redis-password
{{- else if eq .component "gatewayPlugin" -}}gateway-plugin-redis-password
{{- else if eq .component "gpuOptimizer" -}}gpu-optimizer-redis-password
{{- else if eq .component "redis" -}}redis-password
{{- else -}}
{{- fail (printf "aibrix.redis.connectionPasswordKey: unknown component %q" .component) -}}
{{- end -}}
{{- end -}}
