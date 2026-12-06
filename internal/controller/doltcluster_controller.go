package controller

import (
	"context"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	gascityv1alpha1 "github.com/gastownhall/gascity-operator/api/v1alpha1"
)

// DoltClusterReconciler reconciles DoltCluster objects.
type DoltClusterReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// OperatorNamespace is the namespace the operator runs in; its Pods may
	// reach Dolt's port, for the operator's TCP probe.
	OperatorNamespace string
}

// +kubebuilder:rbac:groups=gascity.com,resources=doltclusters,verbs=get;list;watch
// +kubebuilder:rbac:groups=gascity.com,resources=doltclusters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

const requeueRefused = 15 * time.Second

// Reconcile makes the namespace's DoltCluster match its spec.
func (r *DoltClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	dc := &gascityv1alpha1.DoltCluster{}
	if err := r.Get(ctx, req.NamespacedName, dc); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !dc.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	winner, err := doltWinner(ctx, r.Client, dc.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	if winner != dc.Name {
		// Another DoltCluster keeps the namespace's place. This one creates
		// nothing, and its status does not claim to be observed.
		dc.Status.Phase = gascityv1alpha1.DoltPhasePending
		setCondition(&dc.Status.Conditions, dc.Generation, ConditionReady, metav1.ConditionFalse, ReasonOnlyOneDolt,
			fmt.Sprintf("Stage 1 allows one DoltCluster per namespace; %q holds it.", winner))
		return ctrl.Result{RequeueAfter: requeueRefused}, r.Status().Update(ctx, dc)
	}

	sts := DoltStatefulSet(dc)
	if err := applyStatefulSet(ctx, r.Client, r.Scheme, dc, sts); err != nil {
		return ctrl.Result{}, err
	}
	svc := DoltService(dc)
	if err := upsert(ctx, r.Client, r.Scheme, dc, svc, func() {
		want := DoltService(dc)
		svc.Labels = want.Labels
		svc.Spec.Selector = want.Spec.Selector
		svc.Spec.Ports = want.Spec.Ports
	}); err != nil {
		return ctrl.Result{}, err
	}
	np := DoltNetworkPolicy(dc, r.OperatorNamespace)
	if err := upsert(ctx, r.Client, r.Scheme, dc, np, func() {
		want := DoltNetworkPolicy(dc, r.OperatorNamespace)
		np.Labels = want.Labels
		np.Spec = want.Spec
	}); err != nil {
		return ctrl.Result{}, err
	}

	current := &appsv1.StatefulSet{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: dc.Namespace, Name: sts.Name}, current); err != nil {
		return ctrl.Result{}, err
	}
	host, port := DoltEndpoint(dc.Name, dc.Namespace)
	dc.Status.ObservedGeneration = dc.Generation
	dc.Status.Endpoint = fmt.Sprintf("%s:%d", host, port)
	dc.Status.ReadyReplicas = current.Status.ReadyReplicas
	if current.Status.ReadyReplicas >= 1 {
		dc.Status.Phase = gascityv1alpha1.DoltPhaseReady
		setCondition(&dc.Status.Conditions, dc.Generation, ConditionReady, metav1.ConditionTrue, ReasonStatefulSetReady, "The Dolt server is ready.")
	} else {
		dc.Status.Phase = gascityv1alpha1.DoltPhasePending
		setCondition(&dc.Status.Conditions, dc.Generation, ConditionReady, metav1.ConditionFalse, ReasonStatefulSetWait, "The Dolt server is not ready.")
	}
	return ctrl.Result{}, r.Status().Update(ctx, dc)
}

// doltWinner lists the namespace's DoltClusters and returns the one that keeps
// the place ("" when there is none).
func doltWinner(ctx context.Context, c client.Client, ns string) (string, error) {
	list := &gascityv1alpha1.DoltClusterList{}
	if err := c.List(ctx, list, client.InNamespace(ns)); err != nil {
		return "", err
	}
	var cs []Candidate
	for i := range list.Items {
		d := &list.Items[i]
		if !d.DeletionTimestamp.IsZero() {
			continue
		}
		cs = append(cs, Candidate{
			Name:    d.Name,
			Created: d.CreationTimestamp.Time,
			Holder:  d.Status.ObservedGeneration > 0 || ownsStatefulSet(ctx, c, d, DoltStatefulSetName(d.Name)),
		})
	}
	return Winner(cs), nil
}

// SetupWithManager registers the reconciler. A change of the object's own
// status does not wake it: the City writes a timestamp in its status at each
// pass, and would otherwise reconcile itself in a loop (every 2 s while the
// store does not answer). It looks again by its own requeue.
func (r *DoltClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&gascityv1alpha1.DoltCluster{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&appsv1.StatefulSet{}).
		Owns(&corev1.Service{}).
		Owns(&networkingv1.NetworkPolicy{}).
		Complete(r)
}
