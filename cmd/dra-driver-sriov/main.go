package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/urfave/cli/v2"

	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/cdi"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/cni"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/controller"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/devicestate"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/driver"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/flags"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/nri"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/podmanager"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"

	sriovdrav1alpha1 "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/api/sriovdra/v1alpha1"
)

func main() {
	if err := newApp().Run(os.Args); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func newApp() *cli.App {
	flagsOptions := &types.Flags{
		LoggingConfig: flags.NewLoggingConfig(),
	}
	cliFlags := []cli.Flag{
		&cli.StringFlag{
			Name:        "node-name",
			Usage:       "The name of the node to be worked on.",
			Required:    true,
			Destination: &flagsOptions.NodeName,
			EnvVars:     []string{"NODE_NAME"},
		},
		&cli.StringFlag{
			Name:        "cdi-root",
			Usage:       "Absolute path to the directory where CDI files will be generated.",
			Value:       "/var/run/cdi",
			Destination: &flagsOptions.CdiRoot,
			EnvVars:     []string{"CDI_ROOT"},
		},
		&cli.StringFlag{
			Name:        "kubelet-registrar-directory-path",
			Usage:       "Absolute path to the directory where kubelet stores plugin registrations.",
			Value:       kubeletplugin.KubeletRegistryDir,
			Destination: &flagsOptions.KubeletRegistrarDirectoryPath,
			EnvVars:     []string{"KUBELET_REGISTRAR_DIRECTORY_PATH"},
		},
		&cli.StringFlag{
			Name:        "kubelet-plugins-directory-path",
			Usage:       "Absolute path to the directory where kubelet stores plugin data.",
			Value:       kubeletplugin.KubeletPluginsDir,
			Destination: &flagsOptions.KubeletPluginsDirectoryPath,
			EnvVars:     []string{"KUBELET_PLUGINS_DIRECTORY_PATH"},
		},
		&cli.IntFlag{
			Name:        "healthcheck-port",
			Usage:       "Port to start a gRPC healthcheck service. When positive, a literal port number. When zero, a random port is allocated. When negative, the healthcheck service is disabled.",
			Value:       -1,
			Destination: &flagsOptions.HealthcheckPort,
			EnvVars:     []string{"HEALTHCHECK_PORT"},
		},
		&cli.StringFlag{
			Name:        "metrics-bind-address",
			Usage:       "Address on which to serve controller metrics. Set to 0 to disable the metrics server.",
			Value:       "0",
			Destination: &flagsOptions.MetricsBindAddress,
			EnvVars:     []string{"METRICS_BIND_ADDRESS"},
		},
		&cli.StringFlag{
			Name:        "default-interface-prefix",
			Usage:       "Default interface prefix to be used for the virtual functions.",
			Value:       "vfnet",
			Destination: &flagsOptions.DefaultInterfacePrefix,
			EnvVars:     []string{"DEFAULT_INTERFACE_PREFIX"},
		},
		&cli.BoolFlag{
			Name:        "enable-device-metadata",
			Usage:       "Enable DRA in-container device metadata files for prepared devices.",
			Value:       false,
			Destination: &flagsOptions.EnableDeviceMetadata,
			EnvVars:     []string{"ENABLE_DEVICE_METADATA"},
		},
		&cli.StringFlag{
			Name:        "namespace",
			Usage:       "Namespace where the driver should watch for SriovResourcePolicy resources.",
			Value:       "dra-driver-sriov",
			Destination: &flagsOptions.Namespace,
			EnvVars:     []string{"NAMESPACE"},
		},
		&cli.StringFlag{
			Name:        "configuration-mode",
			Usage:       "Configuration mode: STANDALONE or MULTUS.",
			Value:       string(consts.ConfigurationModeStandalone),
			Destination: &flagsOptions.ConfigurationMode,
			EnvVars:     []string{"CONFIGURATION_MODE"},
		},
		&cli.DurationFlag{
			Name:        "prepare-status-timeout",
			Usage:       "Time limit for the ResourceClaim status updates of one prepare request, for example 10s. Time spent preparing the devices is not counted.",
			Value:       consts.DefaultPrepareStatusTimeout,
			Destination: &flagsOptions.PrepareStatusTimeout,
			EnvVars:     []string{"PREPARE_STATUS_TIMEOUT"},
		},
		&cli.BoolFlag{
			Name:        "multus-auto-attach",
			Usage:       "Select existing resource-annotated NADs for allocated VFs in MULTUS mode",
			Destination: &flagsOptions.MultusAutoAttach,
			EnvVars:     []string{"MULTUS_AUTO_ATTACH"},
		},
	}
	cliFlags = append(cliFlags, flagsOptions.KubeClientConfig.Flags()...)
	cliFlags = append(cliFlags, flagsOptions.LoggingConfig.Flags()...)

	app := &cli.App{
		Name:            "dra-driver-sriov",
		Usage:           "dra-driver-sriov implements a DRA driver plugin for SR-IOV virtual functions.",
		ArgsUsage:       " ",
		HideHelpCommand: true,
		Flags:           cliFlags,
		Before: func(c *cli.Context) error {
			if c.Args().Len() > 0 {
				return fmt.Errorf("arguments not supported: %v", c.Args().Slice())
			}
			if flagsOptions.PrepareStatusTimeout <= 0 {
				return fmt.Errorf("prepare-status-timeout must be positive, got %v", flagsOptions.PrepareStatusTimeout)
			}
			return flagsOptions.LoggingConfig.Apply()
		},
		Action: func(c *cli.Context) error {
			ctx := c.Context
			clientSets, err := flagsOptions.KubeClientConfig.NewClientSets()
			if err != nil {
				return fmt.Errorf("create client: %v", err)
			}

			config := &types.Config{
				Flags:     flagsOptions,
				K8sClient: clientSets,
			}

			return RunPlugin(ctx, config)
		},
	}

	return app
}

// RunPlugin initializes and runs the sriov DRA plugin stack.
func RunPlugin(ctx context.Context, config *types.Config) error {
	if config.Flags.MultusAutoAttach &&
		config.Flags.ConfigurationMode != string(consts.ConfigurationModeMultus) {
		return fmt.Errorf("multus-auto-attach requires MULTUS configuration mode")
	}
	// set the loggers
	logger := klog.FromContext(ctx)
	ctrl.SetLogger(logger)

	err := os.MkdirAll(config.DriverPluginPath(), 0750)
	if err != nil {
		return err
	}

	info, err := os.Stat(config.Flags.CdiRoot)
	switch {
	case err != nil && os.IsNotExist(err):
		err := os.MkdirAll(config.Flags.CdiRoot, 0750)
		if err != nil {
			return err
		}
	case err != nil:
		return err
	case !info.IsDir():
		return fmt.Errorf("path for cdi file generation is not a directory: %q", config.Flags.CdiRoot)
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT)
	defer stop()
	ctx, cancel := context.WithCancelCause(ctx)
	config.CancelMainCtx = cancel

	cdiHandler, err := cdi.NewHandler(config.Flags.CdiRoot)
	if err != nil {
		return fmt.Errorf("unable to create CDI handler: %v", err)
	}

	// create device state manager
	deviceStateManager, err := devicestate.NewManager(config, cdiHandler, devicestate.NewDeviceInfoStore())
	if err != nil {
		return err
	}

	// create pod manager
	podManager, err := podmanager.NewPodManager(config)
	if err != nil {
		return err
	}

	// start driver
	dvr, err := driver.Start(ctx, config, deviceStateManager, podManager, cdiHandler)
	if err != nil {
		return fmt.Errorf("failed to start DRA driver: %w", err)
	}

	// Set up the republish callback so the device state manager can trigger resource republishing
	deviceStateManager.SetRepublishCallback(dvr.PublishResources)

	// create controller manager
	restConfig, err := config.Flags.KubeClientConfig.NewClientSetConfig()
	if err != nil {
		return fmt.Errorf("failed to create REST config: %w", err)
	}

	logger.Info("Configuring controller manager", "namespace", config.Flags.Namespace)

	// Configure cache to only watch resources in the specified namespace for SriovResourcePolicy
	// while allowing cluster-wide access for other resources like Nodes
	cacheOpts := cache.Options{
		ByObject: map[client.Object]cache.ByObject{
			&sriovdrav1alpha1.SriovResourcePolicy{}: {
				Namespaces: map[string]cache.Config{
					config.Flags.Namespace: {},
				},
			},
		},
	}

	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
		Scheme: flags.Scheme,
		Logger: logger,
		Cache:  cacheOpts,
		Metrics: metricsserver.Options{
			BindAddress: config.Flags.MetricsBindAddress,
		},
	})
	if err != nil {
		return fmt.Errorf("failed to create controller manager: %w", err)
	}

	// create and setup resource policy controller
	resourcePolicyController := controller.NewSriovResourcePolicyReconciler(config.K8sClient.Client, config.Flags.NodeName, config.Flags.Namespace, deviceStateManager)
	if err := resourcePolicyController.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("failed to setup resource policy controller: %w", err)
	}

	// start controller manager
	go func() {
		logger.Info("Starting controller manager")
		if err := mgr.Start(ctx); err != nil {
			logger.Error(err, "Failed to start controller manager")
			cancel(fmt.Errorf("controller manager failed: %w", err))
		}
	}()

	logger.Info("Waiting for cache to sync")
	synced := mgr.GetCache().WaitForCacheSync(ctx)
	if !synced {
		logger.Error(fmt.Errorf("cache not synced"), "Cache not synced")
		cancel(fmt.Errorf("cache not synced"))
		return fmt.Errorf("cache not synced")
	}
	logger.Info("Cache synced")

	// create cni runtime
	cniRuntime := cni.New(consts.DriverName, []string{"/opt/cni/bin"})

	// register to NRI unless MULTUS mode is set
	var nriPlugin *nri.Plugin
	if consts.ConfigurationMode(config.Flags.ConfigurationMode) != consts.ConfigurationModeMultus {
		nriPlugin, err = nri.NewNRIPlugin(config, podManager, cniRuntime, dvr)
		if err != nil {
			return fmt.Errorf("failed to create NRI plugin: %w", err)
		}
		err = nriPlugin.Start(ctx)
		if err != nil {
			return fmt.Errorf("failed to start NRI plugin: %w", err)
		}
		logger.Info("NRI plugin started")
	} else {
		logger.Info("NRI plugin disabled due to MULTUS configuration mode")
	}

	<-ctx.Done()
	// restore default signal behavior as soon as possible in case graceful
	// shutdown gets stuck.
	stop()
	if err := context.Cause(ctx); err != nil && !errors.Is(err, context.Canceled) {
		// A canceled context is the normal case here when the process receives
		// a signal. Only log the error for more interesting cases.
		logger.Error(err, "error from context")
	}
	logger.V(1).Info("Shutting down")
	if nriPlugin != nil {
		nriPlugin.Stop()
	}
	err = dvr.Shutdown(logger)
	if err != nil {
		logger.Error(err, "Unable to cleanly shutdown driver")
	}
	logger.V(1).Info("Successful driver shutdown")

	return nil
}
