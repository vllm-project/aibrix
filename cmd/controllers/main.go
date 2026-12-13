/*
Copyright 2024 The Aibrix Team.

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

package main

import (
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"

	rayclusterv1 "github.com/ray-project/kuberay/ray-operator/apis/ray/v1"
	autoscalingv1alpha1 "github.com/vllm-project/aibrix/api/autoscaling/v1alpha1"
	modelv1alpha1 "github.com/vllm-project/aibrix/api/model/v1alpha1"
	orchestrationv1alpha1 "github.com/vllm-project/aibrix/api/orchestration/v1alpha1"
	"github.com/vllm-project/aibrix/pkg/features"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/vllm-project/aibrix/pkg/cert"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/klog/v2"
	"k8s.io/klog/v2/klogr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	"github.com/vllm-project/aibrix/pkg/cache"
	cfg "github.com/vllm-project/aibrix/pkg/config"
	"github.com/vllm-project/aibrix/pkg/controller"
	"github.com/vllm-project/aibrix/pkg/controller/modeladapter"
	"github.com/vllm-project/aibrix/pkg/controller/modelclaim"
	apiwebhook "github.com/vllm-project/aibrix/pkg/webhook"
	//+kubebuilder:scaffold:imports
)

const (
	defaultLeaseDuration              = 15 * time.Second
	defaultRenewDeadline              = 10 * time.Second
	defaultRetryPeriod                = 2 * time.Second
	defaultControllerCacheSyncTimeout = 2 * time.Minute
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
	//restConfigQPS   = flag.Int("rest-config-qps", 30, "QPS of rest config.")
	//restConfigBurst = flag.Int("rest-config-burst", 50, "Burst of rest config.")
)

func init() {
	// Only register the base kubernetes scheme here
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	scheme.AddUnversionedTypes(metav1.SchemeGroupVersion, &metav1.UpdateOptions{}, &metav1.DeleteOptions{}, &metav1.CreateOptions{})
	//+kubebuilder:scaffold:scheme
}

func RegisterSchemas(scheme *runtime.Scheme) error {
	podAutoscalerEnabled := features.IsControllerEnabled(features.PodAutoscalerController)
	// The model route controller watches ModelAdapter and RayClusterFleet, so it needs both the
	// model and orchestration groups.
	modelRouteEnabled := features.IsControllerEnabled(features.ModelRouteController)
	modelAPIEnabled := features.IsControllerEnabled(features.ModelAdapterController) ||
		features.IsControllerEnabled(features.ModelClaimController) ||
		features.IsControllerEnabled(features.ModelWarmupController) ||
		modelRouteEnabled
	distributedInferenceEnabled := features.IsControllerEnabled(features.DistributedInferenceController)
	kvCacheEnabled := features.IsControllerEnabled(features.KVCacheController)
	stormServiceEnabled := features.IsControllerEnabled(features.StormServiceController)

	if podAutoscalerEnabled {
		utilruntime.Must(autoscalingv1alpha1.AddToScheme(scheme))
	}

	if modelAPIEnabled {
		utilruntime.Must(modelv1alpha1.AddToScheme(scheme))
	}

	if distributedInferenceEnabled {
		// Register KubeRay schema if available. If the KubeRay CRD is not installed,
		// this will succeed but the controller will be skipped during initialization.
		utilruntime.Must(rayclusterv1.AddToScheme(scheme))
	}

	if distributedInferenceEnabled || kvCacheEnabled || stormServiceEnabled || modelRouteEnabled || podAutoscalerEnabled {
		// pod-autoscaler-controller reads and patches StormService objects via WorkloadScale.
		utilruntime.Must(orchestrationv1alpha1.AddToScheme(scheme))
	}

	scheme.AddUnversionedTypes(metav1.SchemeGroupVersion, &metav1.UpdateOptions{}, &metav1.DeleteOptions{}, &metav1.CreateOptions{})
	//+kubebuilder:scaffold:scheme

	return nil
}

func main() {
	var metricsAddr string
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var leaderElectionNamespace string
	var leaseDuration time.Duration
	var renewDeadLine time.Duration
	var leaderElectionResourceLock string
	var leaderElectionId string
	var controllers string
	var modeladapterSchedulerPolicy string
	var modelClaimRequeueDuration time.Duration
	var modelClaimDeletionDrainGrace time.Duration
	var modelClaimDeletionStopTimeout time.Duration
	var enableRuntimeSidecar bool
	var disableWebhook bool
	var debugMode bool
	var qps float64
	var burst int
	flag.Float64Var(&qps, "kube-api-qps", 100, "Maximum QPS to use while talking with Kubernetes API")
	flag.IntVar(&burst, "kube-api-burst", 100, "Maximum burst for throttle while talking with Kubernetes API")
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", false,
		"If set the metrics endpoint is served securely")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	flag.StringVar(&leaderElectionNamespace, "leader-election-namespace", "aibrix-system",
		"This determines the namespace in which the leader election configmap will be created, it will use in-cluster namespace if empty.")
	flag.DurationVar(&leaseDuration, "leader-election-lease-duration", defaultLeaseDuration,
		"leader-election-lease-duration is the duration that non-leader candidates will wait to force acquire leadership. This is measured against time of last observed ack. Default is 15 seconds.")
	flag.DurationVar(&renewDeadLine, "leader-election-renew-deadline", defaultRenewDeadline,
		"leader-election-renew-deadline is the duration that the acting controlplane will retry refreshing leadership before giving up. Default is 10 seconds.")
	flag.StringVar(&leaderElectionResourceLock, "leader-election-resource-lock", resourcelock.LeasesResourceLock,
		"leader-election-resource-lock determines which resource lock to use for leader election, defaults to \"leases\".")
	flag.StringVar(&leaderElectionId, "leader-election-id", "aibrix-controller-manager",
		"leader-election-id determines the name of the resource that leader election will use for holding the leader lock, Default is aibrix-controller-manager.")
	flag.StringVar(&controllers, "controllers", "*", "Comma-separated list of controllers to enable or disable, default value is * which indicates all controllers should be started.")
	flag.StringVar(&modeladapterSchedulerPolicy, "model-adapter-scheduler-policy", modeladapter.DefaultModelAdapterSchedulerPolicy, "model-adapter-scheduler-policy is the name of the scheduler policy to use for model adapter controller.")
	flag.DurationVar(&modelClaimRequeueDuration, "model-claim-requeue-duration", modelclaim.DefaultRequeueDuration,
		"model-claim-requeue-duration is how long the ModelClaim controller waits before it looks at a claim again when nothing changes.")
	flag.DurationVar(&modelClaimDeletionDrainGrace, "model-claim-deletion-drain-grace", modelclaim.DefaultDeletionDrainGrace,
		"model-claim-deletion-drain-grace is how long the engine of a deleted ModelClaim that served keeps running after its route is taken back.")
	flag.DurationVar(&modelClaimDeletionStopTimeout, "model-claim-deletion-stop-timeout", modelclaim.DefaultDeletionStopTimeout,
		"model-claim-deletion-stop-timeout bounds each engine stop when a ModelClaim is deleted.")
	flag.BoolVar(&enableRuntimeSidecar, "enable-runtime-sidecar", false,
		"If set, Runtime management API will be enabled for the metrics, model adapter and model downloading interactions, control plane will not talk to engine directly anymore")
	flag.BoolVar(&disableWebhook, "disable-webhook", false,
		"If set, mutation and validation webhook will be disabled, this will be only used in standalone setup mode for some controllers")
	flag.BoolVar(&debugMode, "debug-mode", false,
		"If set, control plane will talk to localhost nodePort for testing purpose")

	// Initialize the klog
	klog.InitFlags(flag.CommandLine)
	defer klog.Flush()
	flag.Parse()

	// TODO: we will switch to textlogger or zap later
	ctrl.SetLogger(klogr.New()) // nolint:staticcheck

	// initialize the controllers
	if err := features.ValidateControllers(controllers); err != nil {
		setupLog.Error(err, "unable to validate the controllers, please type the right controller names through --controllers")
		os.Exit(1)
	}
	for _, duration := range []struct {
		flag  string
		value time.Duration
	}{
		{"model-claim-requeue-duration", modelClaimRequeueDuration},
		{"model-claim-deletion-drain-grace", modelClaimDeletionDrainGrace},
		{"model-claim-deletion-stop-timeout", modelClaimDeletionStopTimeout},
	} {
		if duration.value <= 0 {
			setupLog.Error(fmt.Errorf("--%s must be positive, got %s", duration.flag, duration.value), "invalid flag")
			os.Exit(1)
		}
	}

	features.InitControllers(controllers)

	var config *rest.Config
	var err error

	// ref: https://github.com/kubernetes-sigs/controller-runtime/issues/878#issuecomment-1002204308
	kubeConfigPath := flag.Lookup("kubeconfig").Value.String()
	if kubeConfigPath == "" {
		setupLog.Info("using in-cluster configuration")
		config = ctrl.GetConfigOrDie()
	} else {
		setupLog.Info(fmt.Sprintf("using configuration from '%s'", kubeConfigPath))
		config, err = clientcmd.BuildConfigFromFlags("", kubeConfigPath)
	}

	if err != nil {
		setupLog.Error(err, "failed to build config from flags")
		os.Exit(1)
	}

	config.QPS = float32(qps)
	config.Burst = burst

	if err := RegisterSchemas(scheme); err != nil {
		setupLog.Error(err, "unable to register schemas")
		os.Exit(1)
	}

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("disabling http/2")
		c.NextProtos = []string{"http/1.1"}
	}

	tlsOpts := []func(*tls.Config){}
	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	runtimeConfig := cfg.NewRuntimeConfig(enableRuntimeSidecar, debugMode, modeladapterSchedulerPolicy)
	runtimeConfig.ModelClaimRequeueDuration = modelClaimRequeueDuration
	runtimeConfig.ModelClaimDeletionDrainGrace = modelClaimDeletionDrainGrace
	runtimeConfig.ModelClaimDeletionStopTimeout = modelClaimDeletionStopTimeout

	var webhookServer webhook.Server
	if !disableWebhook {
		webhookServer = webhook.NewServer(webhook.Options{
			TLSOpts: tlsOpts,
		})
	}

	mgr, err := ctrl.NewManager(config, ctrl.Options{
		Scheme: scheme,
		Metrics: metricsserver.Options{
			BindAddress:   metricsAddr,
			SecureServing: secureMetrics,
			TLSOpts:       tlsOpts,
		},
		WebhookServer:              webhookServer,
		HealthProbeBindAddress:     probeAddr,
		LeaderElection:             enableLeaderElection,
		LeaderElectionID:           leaderElectionId,
		LeaderElectionNamespace:    leaderElectionNamespace,
		LeaderElectionResourceLock: leaderElectionResourceLock,
		LeaseDuration:              &leaseDuration,
		RenewDeadline:              &renewDeadLine,
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "unable to create manager")
		os.Exit(1)
	}

	setupLog.Info("starting cache")
	stopCh := make(chan struct{})
	defer close(stopCh)

	if features.IsControllerEnabled(features.ModelAdapterController) {
		// cache is enabled for model adapter scheduling.
		cache.InitWithOptions(config, stopCh, cache.InitOptions{})
		// All options default to zero values (false, nil, nil)
	}

	certsReady := make(chan struct{})

	if disableWebhook {
		setupLog.Info("Closing the certsReady channel because the webhook is disabled, this is to avoid blocking setupControllers")
		close(certsReady)
	} else {
		if err = cert.CertsManager(mgr, leaderElectionNamespace, certsReady); err != nil {
			setupLog.Error(err, "unable to setup cert rotation")
			os.Exit(1)
		}
	}

	// Initialize controllers
	if err = controller.Initialize(mgr); err != nil {
		setupLog.Error(err, "unable to initialize controllers")
		os.Exit(1)
	}

	// Cert won't be ready until manager starts, so start a goroutine here which
	// will block until the cert is ready before setting up the controllers.
	// Controllers who register after manager starts will start directly.
	go setupControllers(mgr, runtimeConfig, certsReady, disableWebhook)

	//+kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", func(req *http.Request) error {
		if disableWebhook {
			return nil
		}

		select {
		case <-certsReady:
			return mgr.GetWebhookServer().StartedChecker()(req)
		default:
			return errors.New("webhook certificates are not ready")
		}
	}); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// webhookRegistration pairs an admission webhook with the API type it serves.
type webhookRegistration struct {
	name  string
	obj   runtime.Object
	setup func(ctrl.Manager) error
}

var webhookRegistrations = []webhookRegistration{
	{name: "ModelAdapter", obj: &modelv1alpha1.ModelAdapter{}, setup: apiwebhook.SetupModelAdapterWebhook},
	{name: "ModelClaim", obj: &modelv1alpha1.ModelClaim{}, setup: apiwebhook.SetupModelClaimWebhook},
	{name: "ModelWarmup", obj: &modelv1alpha1.ModelWarmup{}, setup: apiwebhook.SetupModelWarmupWebhook},
	{name: "KVCache", obj: &orchestrationv1alpha1.KVCache{}, setup: apiwebhook.SetupKVCacheWebhookWithManager},
	{name: "StormService", obj: &orchestrationv1alpha1.StormService{}, setup: apiwebhook.SetupStormServiceWebhookWithManager},
	{name: "Deployment", obj: &appsv1.Deployment{}, setup: apiwebhook.SetupDeploymentWebhookWithManager},
	{name: "PodAutoscaler", obj: &autoscalingv1alpha1.PodAutoscaler{}, setup: apiwebhook.SetupPodAutoscalerWebhookWithManager},
	{name: "RayClusterFleet", obj: &orchestrationv1alpha1.RayClusterFleet{}, setup: apiwebhook.SetupRayClusterFleetWebhookWithManager},
}

// setupWebhooks registers the admission webhooks whose API types are in the manager's scheme.
// RegisterSchemas adds an API group only when one of its controllers is enabled, so a webhook
// for any other group is skipped rather than failing manager startup.
func setupWebhooks(mgr ctrl.Manager, registrations []webhookRegistration) error {
	for _, w := range registrations {
		_, _, err := mgr.GetScheme().ObjectKinds(w.obj)
		if runtime.IsNotRegisteredError(err) {
			setupLog.Info("skipping webhook: none of the controllers for its API group is enabled", "webhook", w.name)
			continue
		}
		if err == nil {
			err = w.setup(mgr)
		}
		if err != nil {
			setupLog.Error(err, "unable to setup webhook", "webhook", w.name)
			return err
		}
	}
	return nil
}

// TODO: if the argument list will grow, we should create a ControllerSetupOptions struct instead.
func setupControllers(mgr ctrl.Manager, runtimeConfig cfg.RuntimeConfig, certsReady chan struct{}, disableWebhook bool) {
	// The controllers won't work until the webhooks are operating,
	// and the webhook won't work until the certs are all in places.
	if disableWebhook {
		setupLog.Info("webhook setup skipped due to --disable-webhook flag")
	} else {
		setupLog.Info("waiting for the cert generation to complete")
		<-certsReady
		setupLog.Info("certs ready")
		if err := setupWebhooks(mgr, webhookRegistrations); err != nil {
			os.Exit(1)
		}
	}

	// Kind controller registration is encapsulated inside the pkg/controller/controller.go
	// So here we can use more clean registration flow and there's no need to change logics in future.
	if err := controller.SetupWithManager(mgr, runtimeConfig); err != nil {
		setupLog.Error(err, "unable to setup controller")
		os.Exit(1)
	}
}
