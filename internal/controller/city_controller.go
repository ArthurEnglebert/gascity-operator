package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	gascityv1alpha1 "github.com/gastownhall/gascity-operator/api/v1alpha1"
	"github.com/gastownhall/gascity-operator/internal/agentstate"
)

// CityReconciler reconciles City objects.
type CityReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// AgentImage is the operator's own image; an init container copies the
	// city agent out of it into the city Pod.
	AgentImage string
	Prober     StoreProber
	Reader     AgentStateReader
	// OperatorNamespace is where the operator runs: the city's NetworkPolicy
	// lets it reach the agent's port. Empty means no such rule.
	OperatorNamespace string
	// APIServerHost is the address of the cluster's API Service as the
	// operator sees it (KUBERNETES_SERVICE_HOST). It is added to the egress
	// of a city that limits it.
	APIServerHost string
	// NodeLostAfter is how long the node of the supervisor Pod must have been
	// not Ready before the City says so. Zero means DefaultNodeLostAfter.
	NodeLostAfter time.Duration
	// Recorder writes the events on the City. Nil means none.
	Recorder events.EventRecorder
	// Now is injectable for tests.
	Now func() time.Time
}

// The operator reads no Secret, no Pod and creates no Role: none of them
// appears below, and the role file generated from these markers is checked by
// a test. To say that the node of the supervisor is lost it reads one Node, by
// name, and lists the EndpointSlices of the city's namespace (their names are
// generated, so there is no get by name): they hold the name of the Pod and of
// its node, and nothing of what the Pod runs. It deletes no Pod.
//
// +kubebuilder:rbac:groups=gascity.com,resources=cities,verbs=get;list;watch
// +kubebuilder:rbac:groups=gascity.com,resources=cities/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=gascity.com,resources=cities/finalizers;doltclusters/finalizers,verbs=update
// +kubebuilder:rbac:groups=gascity.com,resources=doltclusters,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services;serviceaccounts,verbs=get;list;watch;create;update;patch;delete
// ConfigMaps are read and written by name, never listed or watched: the manager
// reads them straight from the API server (cmd/manager), so the operator does
// not hold a copy of every ConfigMap of the cluster.
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;create;update;patch;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=rolebindings,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles,verbs=bind,resourceNames=gascity-supervisor
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get
// +kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices,verbs=list
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete

const requeueCity = 15 * time.Second

func (r *CityReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Reconcile makes the namespace's City match its spec.
func (r *CityReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	city := &gascityv1alpha1.City{}
	if err := r.Get(ctx, req.NamespacedName, city); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !city.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	winner, err := r.winner(ctx, city.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	if winner != city.Name {
		return r.refuse(ctx, city, gascityv1alpha1.CityPhasePending, ReasonOnlyOne,
			fmt.Sprintf("Stage 1 allows one City per namespace; %q holds it.", winner))
	}
	if names := ReservedEnvNames(city.Spec.Supervisor.Env); len(names) > 0 {
		return r.refuse(ctx, city, gascityv1alpha1.CityPhaseFailed, ReasonReservedEnv,
			"spec.supervisor.env sets names the operator owns: "+strings.Join(names, ", "))
	}

	if err := ValidateCitySpec(city); err != nil {
		return r.refuse(ctx, city, gascityv1alpha1.CityPhaseFailed, ReasonInvalidSpec, err.Error())
	}

	dc, reason, msg, err := r.resolveDolt(ctx, city)
	if err != nil {
		return ctrl.Result{}, err
	}
	if dc == nil {
		return r.refuse(ctx, city, gascityv1alpha1.CityPhasePending, reason, msg)
	}
	host, port := DoltEndpoint(dc.Name, dc.Namespace)
	target := DoltTarget{Host: host, Port: port}

	if err := r.applyObjects(ctx, city, target); err != nil {
		return ctrl.Result{}, err
	}
	sts := &appsv1.StatefulSet{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: city.Namespace, Name: CityName(city.Name)}, sts); err != nil {
		return ctrl.Result{}, err
	}

	// Two reads that only feed the status. Neither changes anything in the
	// cluster: a store that stops answering, or an agent that cannot be
	// reached, never restarts the city.
	storeErr := r.Prober.Probe(ctx, target.Host, target.Port)
	state, agentErr := r.Reader.Read(ctx, city)

	prevErr, prevRestarts := city.Status.LastError, city.Status.SupervisorRestarts
	wasLost := meta.IsStatusConditionTrue(city.Status.Conditions, ConditionSupervisorNodeLost)
	loss := r.supervisorNodeLoss(ctx, city)
	r.fillStatus(city, sts, storeErr, state, agentErr, loss)
	if err := r.Status().Update(ctx, city); err != nil {
		return ctrl.Result{RequeueAfter: requeueCity}, err
	}
	// Events only for what changed since the status that was stored, and only
	// once that status is stored: a pass that is repeated says nothing twice.
	if state != nil && agentErr == nil {
		r.emitEvents(city, state, prevErr, prevRestarts)
	}
	// One event per episode: the condition stored before this pass was not True.
	if loss.lost() && !wasLost {
		r.emitNodeLost(city, loss.Message)
	}
	return ctrl.Result{RequeueAfter: requeueCity}, nil
}

// winner returns the City that keeps the namespace's place. A City holds it
// once it owns the StatefulSet; before that, the oldest wins, and on a tie the
// smaller name.
func (r *CityReconciler) winner(ctx context.Context, ns string) (string, error) {
	list := &gascityv1alpha1.CityList{}
	if err := r.List(ctx, list, client.InNamespace(ns)); err != nil {
		return "", err
	}
	var cs []Candidate
	for i := range list.Items {
		c := &list.Items[i]
		if !c.DeletionTimestamp.IsZero() {
			continue
		}
		cs = append(cs, Candidate{
			Name:    c.Name,
			Created: c.CreationTimestamp.Time,
			Holder:  ownsStatefulSet(ctx, r.Client, c, CityName(c.Name)),
		})
	}
	return Winner(cs), nil
}

// refuse records why nothing was created, and looks again later.
func (r *CityReconciler) refuse(ctx context.Context, city *gascityv1alpha1.City, phase, reason, msg string) (ctrl.Result, error) {
	city.Status.Phase = phase
	setCondition(&city.Status.Conditions, city.Generation, ConditionReady, metav1.ConditionFalse, reason, msg)
	return ctrl.Result{RequeueAfter: requeueCity}, r.Status().Update(ctx, city)
}

// resolveDolt finds the DoltCluster the city uses: the one named by
// spec.dolt.clusterRef, else the namespace's only one. When there is none it
// returns a reason and a message.
func (r *CityReconciler) resolveDolt(ctx context.Context, city *gascityv1alpha1.City) (*gascityv1alpha1.DoltCluster, string, string, error) {
	if ref := city.Spec.Dolt.ClusterRef; ref != nil && ref.Name != "" {
		dc := &gascityv1alpha1.DoltCluster{}
		err := r.Get(ctx, types.NamespacedName{Namespace: city.Namespace, Name: ref.Name}, dc)
		if apierrors.IsNotFound(err) {
			return nil, ReasonDoltNotFound, fmt.Sprintf("DoltCluster %q does not exist in this namespace.", ref.Name), nil
		}
		return dc, "", "", err
	}
	name, err := doltWinner(ctx, r.Client, city.Namespace)
	if err != nil {
		return nil, "", "", err
	}
	if name == "" {
		return nil, ReasonNoDoltCluster, "There is no DoltCluster in this namespace; the operator does not create one.", nil
	}
	dc := &gascityv1alpha1.DoltCluster{}
	return dc, "", "", r.Get(ctx, types.NamespacedName{Namespace: city.Namespace, Name: name}, dc)
}

// applyObjects creates or updates everything the city needs.
func (r *CityReconciler) applyObjects(ctx context.Context, city *gascityv1alpha1.City, target DoltTarget) error {
	for _, name := range []string{SupervisorServiceAccountName(city.Name), AgentServiceAccountName(city.Name)} {
		sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: city.Namespace}}
		isAgent := name == AgentServiceAccountName(city.Name)
		if err := upsert(ctx, r.Client, r.Scheme, city, sa, func() {
			sa.Labels = CityLabels(city.Name)
			if isAgent {
				// Pods of sessions run as this account and need no API token.
				sa.AutomountServiceAccountToken = ptr.To(false)
				// gc sets no imagePullSecrets on the Pods it creates, so they
				// come from this account. The merge leaves what somebody else
				// added to it.
				merged, owned := mergePullSecrets(sa.ImagePullSecrets, sa.Annotations[AnnotationPullSecrets], sessionPullSecrets(city))
				sa.ImagePullSecrets = merged
				if owned == "" {
					delete(sa.Annotations, AnnotationPullSecrets)
				} else {
					if sa.Annotations == nil {
						sa.Annotations = map[string]string{}
					}
					sa.Annotations[AnnotationPullSecrets] = owned
				}
			}
		}); err != nil {
			return err
		}
	}

	rb := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: SupervisorRoleBindingName(city.Name), Namespace: city.Namespace}}
	if err := upsert(ctx, r.Client, r.Scheme, city, rb, func() {
		want := SupervisorRoleBinding(city)
		rb.Labels = want.Labels
		rb.Subjects = want.Subjects
		if rb.RoleRef.Name == "" { // roleRef cannot change after creation
			rb.RoleRef = want.RoleRef
		}
	}); err != nil {
		return err
	}

	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: city.Name, Namespace: city.Namespace}}
	if err := upsert(ctx, r.Client, r.Scheme, city, svc, func() {
		want := CityService(city)
		svc.Labels = want.Labels
		svc.Spec.Selector = want.Spec.Selector
		svc.Spec.Ports = want.Spec.Ports
		svc.Spec.PublishNotReadyAddresses = true
		if svc.CreationTimestamp.IsZero() { // clusterIP cannot change after creation
			svc.Spec.ClusterIP = corev1.ClusterIPNone
		}
	}); err != nil {
		return err
	}

	if err := r.applyNetworkPolicies(ctx, city); err != nil {
		return err
	}

	// supervisor.toml and the API's Service, before the StatefulSet whose Pod
	// mounts the file.
	if err := r.applySupervisorAPI(ctx, city); err != nil {
		return err
	}

	return applyStatefulSet(ctx, r.Client, r.Scheme, city, CityStatefulSet(city, target, r.AgentImage))
}

// applySupervisorAPI makes the ConfigMap that holds supervisor.toml and the
// Service of the API match spec.supervisor.api, and removes the ones this City
// made when the field is gone (an object of the same name that this City does
// not control is left alone). The Pod is replaced by the change of the hash the
// StatefulSet's template carries, not by anything here.
func (r *CityReconciler) applySupervisorAPI(ctx context.Context, city *gascityv1alpha1.City) error {
	if apiSpec(city) == nil {
		for _, obj := range []client.Object{
			&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: SupervisorConfigMapName(city.Name), Namespace: city.Namespace}},
			&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: SupervisorAPIServiceName(city.Name), Namespace: city.Namespace}},
		} {
			if err := r.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return err
			}
			if metav1.IsControlledBy(obj, city) {
				if err := r.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
					return err
				}
			}
		}
		return nil
	}

	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: SupervisorConfigMapName(city.Name), Namespace: city.Namespace}}
	if err := upsert(ctx, r.Client, r.Scheme, city, cm, func() {
		want := SupervisorConfigMap(city)
		cm.Labels = want.Labels
		cm.Data = want.Data
	}); err != nil {
		return err
	}
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: SupervisorAPIServiceName(city.Name), Namespace: city.Namespace}}
	return upsert(ctx, r.Client, r.Scheme, city, svc, func() {
		want := CityAPIService(city)
		svc.Labels = want.Labels
		svc.Spec.Selector = want.Spec.Selector
		svc.Spec.Ports = want.Spec.Ports
		svc.Spec.PublishNotReadyAddresses = want.Spec.PublishNotReadyAddresses
		if svc.CreationTimestamp.IsZero() { // the type cannot change after creation
			svc.Spec.Type = want.Spec.Type
		}
	})
}

// applyNetworkPolicies makes the city's NetworkPolicies match the spec, and
// removes the ones this City made when the spec no longer wants them. A policy
// that this City does not control is never removed; one of the same name that
// has no owner is taken over when the spec wants it, like the other objects of
// the city.
func (r *CityReconciler) applyNetworkPolicies(ctx context.Context, city *gascityv1alpha1.City) error {
	wanted := map[string]bool{}
	for _, want := range CityNetworkPolicies(city, r.OperatorNamespace, r.APIServerHost) {
		want := want
		wanted[want.Name] = true
		np := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: want.Name, Namespace: want.Namespace}}
		if err := upsert(ctx, r.Client, r.Scheme, city, np, func() {
			np.Labels = want.Labels
			np.Spec = want.Spec
		}); err != nil {
			return err
		}
	}
	for _, name := range []string{SupervisorNetworkPolicyName(city.Name), SessionsNetworkPolicyName(city.Name)} {
		if wanted[name] {
			continue
		}
		np := &networkingv1.NetworkPolicy{}
		err := r.Get(ctx, types.NamespacedName{Namespace: city.Namespace, Name: name}, np)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		if metav1.IsControlledBy(np, city) {
			if err := r.Delete(ctx, np); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
	}
	return nil
}

// fillStatus writes phase, conditions and what the agent reported.
func (r *CityReconciler) fillStatus(city *gascityv1alpha1.City, sts *appsv1.StatefulSet, storeErr error, st *agentstate.State, agentErr error, loss nodeLoss) {
	gen := city.Generation
	s := &city.Status
	s.ObservedGeneration = gen
	conds := &s.Conditions

	setCondition(conds, gen, ConditionSupervisorNodeLost, loss.Status, loss.Reason, loss.Message)
	if loss.lost() {
		// Starting would say that the Pod is on its way; it is not. Whatever
		// the agent reports (it may still answer when only the kubelet is
		// gone), the city is Degraded until the node is back or the Pod is
		// deleted.
		defer func() { s.Phase = gascityv1alpha1.CityPhaseDegraded }()
	}

	if storeErr == nil {
		setCondition(conds, gen, ConditionStoreReachable, metav1.ConditionTrue, ReasonStoreAnswers, "The Dolt Service accepts connections.")
	} else {
		setCondition(conds, gen, ConditionStoreReachable, metav1.ConditionFalse, ReasonStoreSilent, "The Dolt Service does not accept connections.")
	}

	if st == nil || agentErr != nil {
		setCondition(conds, gen, ConditionSupervisorRunning, metav1.ConditionUnknown, ReasonAgentUnreachable, "The city agent cannot be reached.")
		if loss.lost() {
			setCondition(conds, gen, ConditionReady, metav1.ConditionFalse, ReasonNodeLost,
				"The city agent cannot be reached and the node of the supervisor Pod is lost; see the "+ConditionSupervisorNodeLost+" condition.")
		} else {
			setCondition(conds, gen, ConditionReady, metav1.ConditionFalse, ReasonWaitingForPod, "The city agent cannot be reached; the Pod may be starting.")
		}
		s.Phase = cityPhase(sts.Status.Replicas > 0, nil, "")
		return
	}

	s.PodName = CityName(city.Name) + "-0"
	s.GCVersion = st.GCVersion
	s.LastError = st.LastError
	s.SupervisorRestarts = st.SupervisorRestarts
	s.LastAgentReport = &metav1.Time{Time: r.now()}
	s.Phase = cityPhase(true, st, st.LastError)

	if st.SupervisorRunning {
		setCondition(conds, gen, ConditionSupervisorRunning, metav1.ConditionTrue, ReasonSupervisorUp, "gc supervisor run is running.")
	} else {
		setCondition(conds, gen, ConditionSupervisorRunning, metav1.ConditionFalse, ReasonSupervisorDown, "gc supervisor run is not running.")
	}
	if st.CityOpen {
		setCondition(conds, gen, ConditionReady, metav1.ConditionTrue, ReasonCityOpen, "The city answers.")
	} else {
		setCondition(conds, gen, ConditionReady, metav1.ConditionFalse, ReasonCityNotOpen, notOpenMessage(st.LastError))
	}
}

// SetupWithManager registers the reconciler. A change of the object's own
// status does not wake it: the City writes a timestamp in its status at each
// pass, and would otherwise reconcile itself in a loop (every 2 s while the
// store does not answer). It looks again by its own requeue.
func (r *CityReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&gascityv1alpha1.City{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&appsv1.StatefulSet{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.ServiceAccount{}).
		Owns(&rbacv1.RoleBinding{}).
		Owns(&networkingv1.NetworkPolicy{}).
		Complete(r)
}
