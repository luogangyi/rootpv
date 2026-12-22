/*
 * Copyright (c) 2026 OpenFuyao Contributors.
 * RootPV is licensed under Mulan PSL v2.
 * You can use this software according to the terms and conditions of the Mulan PSL v2.
 * You may obtain a copy of Mulan PSL v2 at:
 * http://license.coscl.org.cn/MulanPSL2
 * THIS SOFTWARE IS PROVIDED ON AN "AS IS" BASIS, WITHOUT WARRANTIES OF ANY KIND,
 * EITHER EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO NON-INFRINGEMENT,
 * MERCHANTABILITY OR FIT FOR A PARTICULAR PURPOSE.
 * See the Mulan PSL v2 for more details.
 */

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"gitcode.com/openFuyao/rootpv/internal/autopvc"
	"gitcode.com/openFuyao/rootpv/internal/config"
	"gitcode.com/openFuyao/rootpv/internal/httpapi"
	"gitcode.com/openFuyao/rootpv/internal/node"
	"gitcode.com/openFuyao/rootpv/internal/runtimecatalog"
)

func main() {
	var opts options
	flag.StringVar(&opts.addr, "addr", ":9443", "HTTPS webhook listen address")
	flag.StringVar(&opts.metricsAddr, "metrics-addr", ":8080", "HTTP health and metrics listen address")
	flag.StringVar(&opts.certFile, "tls-cert-file", "/tls/tls.crt", "TLS certificate file")
	flag.StringVar(&opts.keyFile, "tls-private-key-file", "/tls/tls.key", "TLS private key file")
	flag.StringVar(&opts.runtimeClassMode, "runtime-class-mode", string(config.RuntimeClassModeInject), "RuntimeClass mutation mode: inject or preserve")
	flag.BoolVar(&opts.runtimeAdapterCutover, "runtime-adapter-cutover", false, "Use Runtime Adapter admission configuration")
	flag.StringVar(&opts.runtimeAdaptersConfig, "runtime-adapters-config", "", "Runtime Adapter configuration file")
	flag.BoolVar(&opts.runtimeAdapterDiscovery, "runtime-adapter-discovery", true, "Discover runtime adapters and generate the catalog ConfigMap")
	flag.StringVar(&opts.storagePolicyPath, "storage-policy-config", "/etc/persistent-rootfs/storagePolicy.yaml", "Auto PVC policy file")
	flag.Parse()

	if err := run(opts); err != nil {
		log.Fatal(err)
	}
}

type options struct {
	addr                    string
	metricsAddr             string
	certFile                string
	keyFile                 string
	runtimeClassMode        string
	runtimeAdapterCutover   bool
	runtimeAdaptersConfig   string
	runtimeAdapterDiscovery bool
	storagePolicyPath       string
}

type configStore struct{ value atomic.Value }

func newConfigStore(cfg config.Config) *configStore {
	store := &configStore{}
	store.value.Store(cfg)
	return store
}

func (s *configStore) Current() config.Config  { return s.value.Load().(config.Config) }
func (s *configStore) Store(cfg config.Config) { s.value.Store(cfg) }

func run(opts options) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	metricsSrv := startHTTPServer(httpServerSpec{
		addr:    opts.metricsAddr,
		handler: httpapi.NewHealthHandler(),
		label:   "controller health server",
	}, stop)

	cfg, err := buildControllerConfig(opts)
	if err != nil {
		return err
	}
	autoClient := prepareAutoPVCClient(&cfg)
	store := newConfigStore(cfg)
	if opts.runtimeAdapterDiscovery {
		if err := startRuntimeCatalogReconciler(ctx, store, os.Getenv("POD_NAMESPACE")); err != nil {
			return err
		}
	}

	// With discovery enabled, RunPeriodically has already attempted the first sync.
	var controllers wait.Group
	if cfg.StoragePolicy.AutoPVC.Enabled {
		controllers.Start(func() { autopvc.Run(ctx, autoClient, store.Current) })
		defer controllers.Wait()
	}

	webhookSrv := startHTTPServer(httpServerSpec{
		addr:     opts.addr,
		handler:  httpapi.NewAdmissionHandlerWithConfigProvider(store.Current),
		label:    "controller webhook server",
		certFile: opts.certFile,
		keyFile:  opts.keyFile,
	}, stop)

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return errors.Join(webhookSrv.Shutdown(shutdownCtx), metricsSrv.Shutdown(shutdownCtx))
}

type httpServerSpec struct {
	addr     string
	handler  http.Handler
	label    string
	certFile string
	keyFile  string
}

func startHTTPServer(spec httpServerSpec, stop context.CancelFunc) *http.Server {
	srv := &http.Server{Addr: spec.addr, Handler: spec.handler, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		log.Printf("%s listening on %s", spec.label, spec.addr)
		var err error
		if spec.certFile != "" {
			err = srv.ListenAndServeTLS(spec.certFile, spec.keyFile)
		} else {
			err = srv.ListenAndServe()
		}
		if err != nil && err != http.ErrServerClosed {
			log.Printf("%s error: %v", spec.label, err)
			stop()
		}
	}()
	return srv
}

func buildControllerConfig(opts options) (config.Config, error) {
	cfg, err := loadControllerConfig(opts)
	if err != nil {
		return config.Config{}, err
	}
	mode, err := normalizeRuntimeClassMode(opts.runtimeClassMode)
	if err != nil {
		return config.Config{}, err
	}
	cfg.RuntimeClassMode = mode
	configureStorage(&cfg, opts.storagePolicyPath, os.Getenv("POD_NAMESPACE"), os.Getenv("POD_SERVICE_ACCOUNT"))
	return cfg, nil
}

func normalizeRuntimeClassMode(raw string) (config.RuntimeClassMode, error) {
	switch config.RuntimeClassMode(raw) {
	case "", config.RuntimeClassModeInject:
		return config.RuntimeClassModeInject, nil
	case config.RuntimeClassModePreserve:
		return config.RuntimeClassModePreserve, nil
	default:
		return "", fmt.Errorf("unsupported runtime class mode %q", raw)
	}
}

func prepareAutoPVCClient(cfg *config.Config) kubernetes.Interface {
	if !cfg.StoragePolicy.AutoPVC.Enabled {
		return nil
	}
	client, err := controllerClient()
	if err != nil {
		log.Printf("disabling automatic PVC creation: %v", err)
		cfg.StoragePolicy = config.StoragePolicy{}
		return nil
	}
	return client
}

func loadControllerConfig(opts options) (config.Config, error) {
	if opts.runtimeAdapterDiscovery {
		cfg := config.Default()
		cfg.RuntimeAdapterCutover = true
		return cfg, nil
	}
	return config.LoadAdmissionConfig(opts.runtimeAdaptersConfig, opts.runtimeAdapterCutover)
}

func startRuntimeCatalogReconciler(ctx context.Context, store *configStore, namespace string) error {
	if namespace == "" {
		namespace = "rootpv-system"
	}
	client, err := controllerClient()
	if err != nil {
		return err
	}
	reconciler := runtimecatalog.Reconciler{Client: client, Namespace: namespace}
	sync := func() {
		catalog, err := reconciler.Reconcile(ctx)
		if err != nil {
			log.Printf("reconcile runtime adapter catalog: %v", err)
			return
		}
		cfg := store.Current()
		cfg.RuntimeCatalog = catalog
		cfg.RuntimeAdapterCutover = true
		store.Store(cfg)
	}
	node.RunPeriodically(ctx, 2*time.Second, sync)
	return nil
}

func controllerClient() (kubernetes.Interface, error) {
	restConfig, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("controller requires in-cluster config: %w", err)
	}
	return kubernetes.NewForConfig(restConfig)
}

func configureStorage(cfg *config.Config, path, ns, sa string) {
	cfg.StoragePolicy = config.StoragePolicy{}
	cfg.ControllerUser = ""
	if ns == "" || sa == "" {
		log.Print("autoPVC disabled: missing controller identity")
		return
	}
	cfg.ControllerUser = "system:serviceaccount:" + ns + ":" + sa
	policy, err := config.LoadStoragePolicy(path, ns)
	if err != nil {
		log.Printf("autoPVC disabled: %v", err)
		return
	}
	cfg.StoragePolicy = policy
}
