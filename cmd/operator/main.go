package main

import (
	"context"
	"errors"
	"flag"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	workloadsv1alpha1 "github.com/opensoha/soha-operator/api/v1alpha1"
	"github.com/opensoha/soha-operator/internal/controller"
	"go.uber.org/zap/zapcore"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

func main() {
	var metricsAddress string
	var metricsSecure bool
	var probeAddress string
	var leaderElection bool
	var watchNamespace string
	var maxConcurrentReconciles int
	var kubeAPIQPS float64
	var kubeAPIBurst int
	flag.StringVar(&metricsAddress, "metrics-bind-address", "127.0.0.1:8080", "Address for the metrics endpoint.")
	flag.BoolVar(&metricsSecure, "metrics-secure", false, "Serve metrics over HTTPS with authentication and authorization.")
	flag.StringVar(&probeAddress, "health-probe-bind-address", ":8081", "Address for health probes.")
	flag.BoolVar(&leaderElection, "leader-elect", false, "Enable leader election.")
	flag.StringVar(&watchNamespace, "watch-namespace", "", "Watch only these comma-separated namespaces; empty watches all namespaces.")
	flag.IntVar(&maxConcurrentReconciles, "max-concurrent-reconciles", 4, "Maximum number of concurrent WorkloadCronJob reconciles.")
	flag.Float64Var(&kubeAPIQPS, "kube-api-qps", 20, "Maximum QPS to the Kubernetes API server.")
	flag.IntVar(&kubeAPIBurst, "kube-api-burst", 40, "Maximum burst for throttle to the Kubernetes API server.")
	zapOptions := newZapOptions()
	zapOptions.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOptions)).WithValues("service", "soha-operator"))
	setupLog := ctrl.Log.WithName("setup")

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(workloadsv1alpha1.AddToScheme(scheme))

	metricsOpts := metricsserver.Options{BindAddress: metricsAddress}
	if metricsSecure {
		metricsOpts.SecureServing = true
		metricsOpts.FilterProvider = filters.WithAuthenticationAndAuthorization
	}
	options := ctrl.Options{
		Scheme:                        scheme,
		Metrics:                       metricsOpts,
		HealthProbeBindAddress:        probeAddress,
		LeaderElection:                leaderElection,
		LeaderElectionID:              "soha-operator.workloads.soha.io",
		LeaderElectionReleaseOnCancel: true,
		GracefulShutdownTimeout:       ptr.To(30 * time.Second),
		Cache: cache.Options{
			DefaultTransform: cache.TransformStripManagedFields(),
		},
	}
	if namespaces := parseWatchNamespaces(watchNamespace); len(namespaces) > 0 {
		nsMap := make(map[string]cache.Config, len(namespaces))
		for _, ns := range namespaces {
			nsMap[ns] = cache.Config{}
		}
		options.Cache.DefaultNamespaces = nsMap
	}
	restCfg := ctrl.GetConfigOrDie()
	if kubeAPIQPS > 0 {
		restCfg.QPS = float32(kubeAPIQPS)
	}
	if kubeAPIBurst > 0 {
		restCfg.Burst = kubeAPIBurst
	}
	mgr, err := ctrl.NewManager(restCfg, options)
	if err != nil {
		setupLog.Error(err, "unable to create manager", "event", "operator.manager.create_failed")
		os.Exit(1)
	}

	reconciler := &controller.WorkloadCronJobReconciler{
		Client:                  mgr.GetClient(),
		Scheme:                  mgr.GetScheme(),
		MaxConcurrentReconciles: maxConcurrentReconciles,
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create WorkloadCronJob controller", "event", "operator.controller.create_failed")
		os.Exit(1)
	}
	var cacheSynced atomic.Bool
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		if mgr.GetCache().WaitForCacheSync(ctx) {
			cacheSynced.Store(true)
		}
		<-ctx.Done()
		return nil
	})); err != nil {
		setupLog.Error(err, "unable to configure cache sync tracker", "event", "operator.cache_sync.configure_failed")
		os.Exit(1)
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to configure health check", "event", "operator.health_check.configure_failed")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", func(_ *http.Request) error {
		if !cacheSynced.Load() {
			return errors.New("informer cache not synced")
		}
		return nil
	}); err != nil {
		setupLog.Error(err, "unable to configure readiness check", "event", "operator.readiness_check.configure_failed")
		os.Exit(1)
	}

	setupLog.Info("starting manager", "event", "operator.manager.starting")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "manager stopped with an error", "event", "operator.manager.failed")
		os.Exit(1)
	}
}

func parseWatchNamespaces(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if ns := strings.TrimSpace(part); ns != "" {
			out = append(out, ns)
		}
	}
	return out
}

func newZapOptions() zap.Options {
	return zap.Options{
		Development: false,
		EncoderConfigOptions: []zap.EncoderConfigOption{func(config *zapcore.EncoderConfig) {
			config.TimeKey = "timestamp"
			config.NameKey = "component"
			config.MessageKey = "message"
		}},
		TimeEncoder: func(value time.Time, encoder zapcore.PrimitiveArrayEncoder) {
			zapcore.RFC3339NanoTimeEncoder(value.UTC(), encoder)
		},
	}
}
