// SPDX-License-Identifier:Apache-2.0

package k8s // import "go.universe.tf/metallb/internal/k8s"

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"os"

	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	metallbv1beta1 "go.universe.tf/metallb/api/v1beta1"
	metallbv1beta2 "go.universe.tf/metallb/api/v1beta2"

	"go.universe.tf/metallb/internal/config"
	"go.universe.tf/metallb/internal/k8s/controllers"
	"go.universe.tf/metallb/internal/k8s/epslices"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	frrv1beta1 "github.com/metallb/frr-k8s/api/v1beta1"
	discovery "k8s.io/api/discovery/v1"
	policyv1beta1 "k8s.io/api/policy/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/record"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"

	ctrl "sigs.k8s.io/controller-runtime"
)

const (
	DefaultHealthProbePort = 17472

	caName          = "cert"
	caOrganization  = "metallb"
	MLSecretKeyName = "secretkey"
)

var (
	scheme                      = runtime.NewScheme()
	setupLog                    = ctrl.Log.WithName("setup")
	validatingWebhookName       = "metallb-webhook-configuration"
	bgppeerConvertingWebhookCRD = "bgppeers.metallb.io"
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(metallbv1beta1.AddToScheme(scheme))
	utilruntime.Must(metallbv1beta2.AddToScheme(scheme))

	utilruntime.Must(corev1.AddToScheme(scheme))
	utilruntime.Must(appsv1.AddToScheme(scheme))
	utilruntime.Must(policyv1beta1.AddToScheme(scheme))
	utilruntime.Must(rbacv1.AddToScheme(scheme))
	utilruntime.Must(apiext.AddToScheme(scheme))
	utilruntime.Must(discovery.AddToScheme(scheme))
	utilruntime.Must(frrv1beta1.AddToScheme(scheme))

	// +kubebuilder:scaffold:scheme
}

func metricsBindAddress(port int) string {
	if port == 0 {
		return "0"
	}
	return fmt.Sprintf("0.0.0.0:%d", port)
}

// Client watches a Kubernetes cluster and translates events into
// Controller method calls.
type Client struct {
	logger log.Logger

	client           *kubernetes.Clientset
	events           record.EventRecorder
	mgr              manager.Manager
	validateConfig   config.Validate
	ForceSync        func()
	BGPEventCallback func(interface{})
}

// Config specifies the configuration of the Kubernetes
// client/watcher.
type Config struct {
	ProcessName             string
	NodeName                string
	PodName                 string
	MetricsPort             int
	PprofBindAddress        string
	HealthProbeBindAddress  string
	ReadEndpoints           bool
	Logger                  log.Logger
	Namespace               string
	ValidateConfig          config.Validate
	EnableWebhook           bool
	TLSOpt                  func(*tls.Config)
	DisableCertRotation     bool
	MetricsCertDir          string
	WebhookSecretName       string
	CertDir                 string
	CertServiceName         string
	LoadBalancerClass       string
	WebhookWithHTTP2        bool
	WithFRRK8s              bool
	FRRK8sNamespace         string
	FRRK8sSecretPassthrough bool
	Listener
	Layer2StatusChan    <-chan event.GenericEvent
	Layer2StatusFetcher controllers.L2StatusFetcher
	BGPStatusChan       <-chan event.GenericEvent
	BGPPeersFetcher     controllers.PeersForService
	PoolStatusChan      <-chan event.GenericEvent
	PoolCountersFetcher controllers.PoolCountersFetcher
}

// daemonSetOwner returns the controlling DaemonSet of pod, when it has one.
func daemonSetOwner(pod *corev1.Pod) (name, namespace string) {
	if pod == nil {
		return "", ""
	}
	for _, ref := range pod.OwnerReferences {
		if ref.APIVersion != appsv1.SchemeGroupVersion.String() || ref.Kind != "DaemonSet" {
			continue
		}
		if ref.Controller == nil || !*ref.Controller {
			continue
		}
		return ref.Name, pod.Namespace
	}
	return "", ""
}

// New connects to masterAddr, using kubeconfig to authenticate.
//
// The client uses processName to identify itself to the cluster
// (e.g. when logging events).
func New(cfg *Config) (*Client, error) {
	configStateName := "controller"
	configStateLabels := map[string]string{
		"metallb.io/component-type": "controller",
	}

	if cfg.ProcessName == "metallb-speaker" {
		configStateName = "speaker-" + cfg.NodeName
		configStateLabels = map[string]string{
			"metallb.io/component-type": "speaker",
			"metallb.io/node-name":      cfg.NodeName,
		}
	}

	namespaceSelector := cache.ByObject{
		Field: fields.ParseSelectorOrDie(fmt.Sprintf("metadata.namespace=%s", cfg.Namespace)),
	}

	objectsPerNamespace := map[client.Object]cache.ByObject{
		&metallbv1beta1.BFDProfile{}:       namespaceSelector,
		&metallbv1beta1.BGPAdvertisement{}: namespaceSelector,
		&metallbv1beta1.BGPPeer{}:          namespaceSelector,
		&metallbv1beta1.IPAddressPool{}:    namespaceSelector,
		&metallbv1beta1.L2Advertisement{}:  namespaceSelector,
		&metallbv1beta2.BGPPeer{}:          namespaceSelector,
		&metallbv1beta1.Community{}:        namespaceSelector,
		&metallbv1beta1.ServiceBGPStatus{}: namespaceSelector,
		&corev1.Secret{}:                   namespaceSelector,
		&corev1.ConfigMap{}:                namespaceSelector,
		// Each component reads only its own ConfigurationState, while all the
		// speakers write theirs: don't receive the updates of the others.
		&metallbv1beta1.ConfigurationState{}: {
			Field: fields.SelectorFromSet(fields.Set{
				"metadata.namespace": cfg.Namespace,
				"metadata.name":      configStateName,
			}),
		},
	}

	metricsOpts := metricsserver.Options{
		BindAddress:    metricsBindAddress(cfg.MetricsPort),
		SecureServing:  true,
		FilterProvider: filters.WithAuthenticationAndAuthorization,
		CertDir:        cfg.MetricsCertDir,
		TLSOpts:        []func(*tls.Config){cfg.TLSOpt},
	}

	mgrOpts := ctrl.Options{
		Scheme:                 scheme,
		LeaderElection:         false,
		Cache:                  cache.Options{ByObject: objectsPerNamespace},
		WebhookServer:          webhookServer(cfg),
		Metrics:                metricsOpts,
		HealthProbeBindAddress: cfg.HealthProbeBindAddress,
		PprofBindAddress:       cfg.PprofBindAddress,
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), mgrOpts)
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}
	clientset, err := kubernetes.NewForConfig(mgr.GetConfig())
	if err != nil {
		return nil, fmt.Errorf("creating Kubernetes client: %s", err)
	}

	recorder := mgr.GetEventRecorderFor(cfg.ProcessName) //nolint:staticcheck // TODO: migrate to GetEventRecorder

	reloadChan := make(chan event.GenericEvent)
	reload := func() {
		reloadChan <- controllers.NewReloadEvent()
	}

	c := &Client{
		logger:         cfg.Logger,
		client:         clientset,
		events:         recorder,
		mgr:            mgr,
		validateConfig: cfg.ValidateConfig,
		ForceSync:      reload,
	}

	selfPod, err := clientset.CoreV1().Pods(cfg.Namespace).Get(context.TODO(), cfg.PodName, metav1.GetOptions{})
	if err != nil {
		level.Error(cfg.Logger).Log("op", "startup", "error", err, "msg", "unable to get own pod for owner references")
		return nil, err
	}

	if cfg.ConfigChanged != nil {
		if err = (&controllers.ConfigReconciler{
			Client:                  mgr.GetClient(),
			ConfigStateName:         configStateName,
			Logger:                  cfg.Logger,
			Scheme:                  mgr.GetScheme(),
			Namespace:               cfg.Namespace,
			ValidateConfig:          cfg.ValidateConfig,
			Handler:                 cfg.ConfigHandler,
			ForceReload:             reload,
			NodeName:                cfg.NodeName,
			FRRK8sSecretPassthrough: cfg.FRRK8sSecretPassthrough,
		}).SetupWithManager(mgr); err != nil {
			level.Error(c.logger).Log("error", err, "unable to create controller", "config")
			return nil, errors.Join(err, errors.New("unable to create controller for config"))
		}
	}

	if cfg.PoolChanged != nil {
		if err = (&controllers.PoolReconciler{
			Client:          mgr.GetClient(),
			ConfigStateName: configStateName,
			Logger:          cfg.Logger,
			Scheme:          mgr.GetScheme(),
			Namespace:       cfg.Namespace,
			ValidateConfig:  cfg.ValidateConfig,
			Handler:         cfg.PoolHandler,
			ForceReload:     reload,
		}).SetupWithManager(mgr); err != nil {
			level.Error(c.logger).Log("error", err, "unable to create controller", "config")
			return nil, errors.Join(err, errors.New("failed to create config reconciler"))
		}

		if err = (&controllers.PoolStatusReconciler{
			Client:          mgr.GetClient(),
			Logger:          cfg.Logger,
			CountersFetcher: cfg.PoolCountersFetcher,
			ReconcileChan:   cfg.PoolStatusChan,
		}).SetupWithManager(mgr); err != nil {
			level.Error(c.logger).Log("error", err, "unable to create controller", "config")
			return nil, errors.Join(err, errors.New("failed to create pool status reconciler"))
		}
	}

	if cfg.NodeChanged != nil {
		if err = (&controllers.NodeReconciler{
			Client:      mgr.GetClient(),
			Logger:      cfg.Logger,
			Scheme:      mgr.GetScheme(),
			Handler:     cfg.NodeHandler,
			NodeName:    cfg.NodeName,
			ForceReload: reload,
		}).SetupWithManager(mgr); err != nil {
			level.Error(c.logger).Log("error", err, "unable to create controller", "node")
			return nil, errors.Join(err, errors.New("failed to create node reconciler"))
		}
	}

	if cfg.WithFRRK8s {
		dsName, dsNamespace := daemonSetOwner(selfPod)
		frrk8sController := controllers.FRRK8sReconciler{
			Client:             mgr.GetClient(),
			Logger:             cfg.Logger,
			Scheme:             mgr.GetScheme(),
			FRRK8sNamespace:    cfg.FRRK8sNamespace,
			NodeName:           cfg.NodeName,
			DaemonSetName:      dsName,
			DaemonSetNamespace: dsNamespace,
		}
		if err := frrk8sController.SetupWithManager(mgr); err != nil {
			level.Error(c.logger).Log("error", err, "unable to create controller", "frrk8s")
			return nil, errors.Join(err, errors.New("failed to create frrk8s reconciler"))
		}
		c.BGPEventCallback = frrk8sController.UpdateConfig

		// Other speakers withdraw FRRConfigurations for nodes that lost their
		// speaker. The pod on that node is deleted when it no longer matches
		// the DaemonSet, often before it can delete the object itself.
		if dsName != "" {
			cleaner := controllers.FRRK8sConfigCleaner{
				Client:             mgr.GetClient(),
				Logger:             cfg.Logger,
				FRRK8sNamespace:    cfg.FRRK8sNamespace,
				DaemonSetName:      dsName,
				DaemonSetNamespace: dsNamespace,
			}
			if err := cleaner.SetupWithManager(mgr); err != nil {
				level.Error(c.logger).Log("error", err, "unable to create controller", "frrk8s-cleaner")
				return nil, errors.Join(err, errors.New("failed to create frrk8s configuration cleaner"))
			}
		}
	}

	if cfg.ReadEndpoints {
		// Set a field indexer so we can retrieve all the endpoints for a given service.
		if err := mgr.GetFieldIndexer().IndexField(context.Background(), &discovery.EndpointSlice{}, epslices.SlicesServiceIndexName, func(rawObj client.Object) []string {
			epSlice, ok := rawObj.(*discovery.EndpointSlice)
			if epSlice == nil {
				level.Error(c.logger).Log("controller", "fieldindexer", "error", "received nil epslice")
				return nil
			}
			if !ok {
				level.Error(c.logger).Log("controller", "fieldindexer", "error", "received object that is not epslice", "object", rawObj.GetObjectKind().GroupVersionKind().Kind)
				return nil
			}
			serviceKey, err := epslices.ServiceKeyForSlice(epSlice)
			if err != nil {
				level.Error(c.logger).Log("controller", "ServiceReconciler", "error", "failed to get service from epslices", "epslice", epSlice.Name, "error", err)
			}
			return []string{serviceKey.String()}
		}); err != nil {
			return nil, err
		}
	}

	// Setup reconciler
	cc := controllers.ConfigurationStateReconciler{
		Client:            mgr.GetClient(),
		Namespace:         cfg.Namespace,
		ConfigStateName:   configStateName,
		ConfigStateLabels: configStateLabels,
		Logger:            cfg.Logger,
		Scheme:            mgr.GetScheme(),
		OwnerPod:          selfPod.DeepCopy(),
	}
	if err := cc.SetupWithManager(mgr); err != nil {
		level.Error(c.logger).Log("error", err, "unable to create controller", "configurationstatus")
		return nil, errors.Join(err, errors.New("failed to create configuration status reconciler"))
	}

	if cfg.ServiceChanged != nil {
		if err = (&controllers.ServiceReconciler{
			Client:            mgr.GetClient(),
			Logger:            cfg.Logger,
			Scheme:            mgr.GetScheme(),
			Handler:           cfg.ServiceHandler,
			Endpoints:         cfg.ReadEndpoints,
			Reload:            reloadChan,
			LoadBalancerClass: cfg.LoadBalancerClass,
		}).SetupWithManager(mgr); err != nil {
			level.Error(c.logger).Log("error", err, "unable to create controller", "service")
			return nil, errors.Join(err, errors.New("failed to create service reconciler"))
		}
	}

	// metallb controller doesn't need this reconciler
	if cfg.Layer2StatusChan != nil {
		if err = (&controllers.Layer2StatusReconciler{
			Client:        mgr.GetClient(),
			Logger:        cfg.Logger,
			NodeName:      cfg.NodeName,
			Namespace:     cfg.Namespace,
			SpeakerPod:    selfPod.DeepCopy(),
			ReconcileChan: cfg.Layer2StatusChan,
			StatusFetcher: cfg.Layer2StatusFetcher,
		}).SetupWithManager(mgr); err != nil {
			level.Error(c.logger).Log("error", err, "unable to create controller", "layer2Status")
		}
	}

	if cfg.BGPStatusChan != nil {
		if err = (&controllers.ServiceBGPStatusReconciler{
			Client:        mgr.GetClient(),
			Logger:        cfg.Logger,
			NodeName:      cfg.NodeName,
			Namespace:     cfg.Namespace,
			SpeakerPod:    selfPod.DeepCopy(),
			ReconcileChan: cfg.BGPStatusChan,
			PeersFetcher:  cfg.BGPPeersFetcher,
		}).SetupWithManager(mgr); err != nil {
			level.Error(c.logger).Log("error", err, "unable to create controller", "layer2Status")
		}
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return nil, errors.Join(err, errors.New("failed to set up health check"))
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return nil, errors.Join(err, errors.New("failed to set up ready check"))
	}

	startListeners := make(chan struct{})
	go func(l log.Logger) {
		<-startListeners
		if cfg.EnableWebhook {
			err := enableWebhook(c.mgr, cfg.ValidateConfig, cfg.Namespace, cfg.Logger)
			if err != nil {
				level.Error(l).Log("error", err, "unable to create", "webhooks")
			}
		}
	}(c.logger)

	if cfg.EnableWebhook && !cfg.DisableCertRotation {
		err = enableCertRotation(startListeners, cfg, mgr)
		if err != nil {
			return nil, errors.Join(err, errors.New("failed to enable cert rotation"))
		}
	} else {
		close(startListeners)
	}

	return c, nil
}

// CreateMlSecret create the memberlist secret.
func (c *Client) CreateMlSecret(namespace, controllerDeploymentName, secretName string) error {
	// Use List instead of Get to differentiate between API errors and non existing secret.
	// Matching error text is prone to future breakage.
	l, err := c.client.CoreV1().Secrets(namespace).List(context.TODO(), metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("metadata.name", secretName).String(),
	})
	if err != nil {
		return err
	}
	if len(l.Items) > 0 {
		level.Debug(c.logger).Log("op", "CreateMlSecret", "msg", "secret already exists, nothing to do")
		return nil
	}

	// Get the controller Deployment info to set secret ownerReference.
	d, err := c.client.AppsV1().Deployments(namespace).Get(context.TODO(), controllerDeploymentName, metav1.GetOptions{})
	if err != nil {
		return err
	}

	// Create the secret key (128 bits).
	secret := make([]byte, 16)
	_, err = rand.Read(secret)
	if err != nil {
		return err
	}
	// base64 encode the secret key as it'll be passed a env variable.
	secretB64 := make([]byte, base64.RawStdEncoding.EncodedLen(len(secret)))
	base64.RawStdEncoding.Encode(secretB64, secret)

	// Create the K8S Secret object.
	_, err = c.client.CoreV1().Secrets(namespace).Create(
		context.TODO(),
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name: secretName,
				OwnerReferences: []metav1.OwnerReference{{
					// d.APIVersion is empty.
					APIVersion: "apps/v1",
					// d.Kind is empty.
					Kind: "Deployment",
					Name: d.Name,
					UID:  d.UID,
				}},
			},
			Data: map[string][]byte{MLSecretKeyName: secretB64},
		},
		metav1.CreateOptions{})
	if err == nil {
		level.Info(c.logger).Log("op", "CreateMlSecret", "msg", "secret successfully created")
	}
	return err
}

// PodIPs returns the IPs of all the pods matched by the labels string.
func (c *Client) PodIPs(namespace, labels string) ([]string, error) {
	pl, err := c.client.CoreV1().Pods(namespace).List(context.TODO(), metav1.ListOptions{LabelSelector: labels})
	if err != nil {
		return nil, err
	}
	iplist := []string{}
	for _, pod := range pl.Items {
		iplist = append(iplist, pod.Status.PodIP)
	}
	return iplist, nil
}

// Run watches for events on the Kubernetes cluster, and dispatches
// calls to the Controller.
func (c *Client) Run(stopCh <-chan struct{}) error {
	ctx := ctrl.SetupSignalHandler()

	level.Info(c.logger).Log("op", "Run", "msg", "Starting Manager")
	if err := c.mgr.Start(ctx); err != nil {
		return err
	}

	return nil
}

// UpdateStatus writes the protected "status" field of svc back into
// the Kubernetes cluster.
func (c *Client) UpdateStatus(svc *corev1.Service) error {
	_, err := c.client.CoreV1().Services(svc.Namespace).UpdateStatus(context.TODO(), svc, metav1.UpdateOptions{})
	return err
}

// Infof logs an informational event about svc to the Kubernetes cluster.
func (c *Client) Infof(svc *corev1.Service, kind, msg string, args ...interface{}) {
	c.events.Eventf(svc, corev1.EventTypeNormal, kind, msg, args...)
}

// Errorf logs an error event about svc to the Kubernetes cluster.
func (c *Client) Errorf(svc *corev1.Service, kind, msg string, args ...interface{}) {
	c.events.Eventf(svc, corev1.EventTypeWarning, kind, msg, args...)
}

func webhookServer(cfg *Config) webhook.Server {
	disableHTTP2 := func(c *tls.Config) {
		if cfg.WebhookWithHTTP2 {
			return
		}
		c.NextProtos = []string{"http/1.1"}
	}

	webhookServerOptions := webhook.Options{
		TLSOpts: []func(*tls.Config){disableHTTP2, cfg.TLSOpt},
		Port:    9443,
	}

	res := webhook.NewServer(webhookServerOptions)
	return res
}
