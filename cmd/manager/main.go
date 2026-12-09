// Command manager is the Gas City operator.
package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	gascityv1alpha1 "github.com/gastownhall/gascity-operator/api/v1alpha1"
	"github.com/gastownhall/gascity-operator/internal/controller"
)

func main() {
	var (
		metricsAddr   string
		probeAddr     string
		leaderElect   bool
		agentImage    string
		operatorNS    string
		leaderElectNS string
		nodeLostAfter time.Duration
	)
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "address of the metrics endpoint; 0 disables it")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "address of the manager's own probes")
	flag.BoolVar(&leaderElect, "leader-elect", false, "elect a leader among several replicas")
	flag.StringVar(&agentImage, "city-agent-image", os.Getenv("CITY_AGENT_IMAGE"), "the operator's own image: an init container copies the city agent out of it")
	flag.StringVar(&operatorNS, "operator-namespace", os.Getenv("POD_NAMESPACE"), "the namespace the operator runs in")
	flag.StringVar(&leaderElectNS, "leader-election-namespace", "", "namespace of the election Lease (default: the operator namespace)")
	flag.DurationVar(&nodeLostAfter, "node-lost-after", controller.DefaultNodeLostAfter, "how long the node of a supervisor Pod must have been not Ready before the City says it is lost (it only says so: nothing is deleted)")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	log := ctrl.Log.WithName("setup")

	if agentImage == "" {
		fail("--city-agent-image (or CITY_AGENT_IMAGE) is required: a city Pod gets its agent from that image")
	}

	if nodeLostAfter <= 0 {
		fail("--node-lost-after must be a positive duration")
	}

	scheme := runtime.NewScheme()
	must(clientgoscheme.AddToScheme(scheme))
	must(gascityv1alpha1.AddToScheme(scheme))

	if leaderElectNS == "" {
		leaderElectNS = operatorNS
	}
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                     scheme,
		Metrics:                    metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress:     probeAddr,
		LeaderElection:             leaderElect,
		LeaderElectionID:           "gascity-operator.gascity.com",
		LeaderElectionNamespace:    leaderElectNS,
		LeaderElectionResourceLock: "leases",
		// The operator reads no Secret and no Pod. It reads a Node by name and
		// lists EndpointSlices to say that the node of a supervisor is lost.
		// Those reads, and any other of a Secret or a Pod, go straight to the
		// API server, where the operator's role refuses all but what it needs,
		// instead of starting an informer that would watch every Secret, Pod,
		// Node and EndpointSlice of the cluster. ConfigMaps (the one that holds
		// supervisor.toml) are read the same way, by name: the operator's role
		// cannot list or watch them, and it keeps no copy of the cluster's
		// ConfigMaps. Their drift, and the state of a node, are found by the
		// periodic pass, not by a watch.
		Client: client.Options{Cache: &client.CacheOptions{
			DisableFor: []client.Object{&corev1.Secret{}, &corev1.Pod{}, &corev1.Node{}, &discoveryv1.EndpointSlice{}, &corev1.ConfigMap{}},
		}},
	})
	if err != nil {
		fail("cannot start the manager: " + err.Error())
	}

	if err := (&controller.DoltClusterReconciler{
		Client: mgr.GetClient(), Scheme: scheme, OperatorNamespace: operatorNS,
	}).SetupWithManager(mgr); err != nil {
		fail("DoltCluster controller: " + err.Error())
	}
	if err := (&controller.CityReconciler{
		Client: mgr.GetClient(), Scheme: scheme, AgentImage: agentImage,
		Prober: controller.TCPProber{}, Reader: controller.HTTPAgentReader{},
		OperatorNamespace: operatorNS,
		NodeLostAfter:     nodeLostAfter,
		// The address of the cluster's API Service, which a city that limits
		// its egress is allowed to reach (empty outside a cluster).
		APIServerHost: os.Getenv("KUBERNETES_SERVICE_HOST"),
		Recorder:      mgr.GetEventRecorder("gascity-operator"),
	}).SetupWithManager(mgr); err != nil {
		fail("City controller: " + err.Error())
	}
	must(mgr.AddHealthzCheck("healthz", healthz.Ping))
	must(mgr.AddReadyzCheck("readyz", healthz.Ping))

	log.Info("starting the manager", "agentImage", agentImage, "operatorNamespace", operatorNS)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		fail("the manager stopped: " + err.Error())
	}
}

func must(err error) {
	if err != nil {
		fail(err.Error())
	}
}

func fail(msg string) {
	fmt.Fprintln(os.Stderr, "manager:", msg)
	os.Exit(1)
}
