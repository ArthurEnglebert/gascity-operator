package controller

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// applyStatefulSet creates desired when it does not exist, and otherwise
// updates **only the pod template** (and the labels).
//
// replicas, volumeClaimTemplates, selector and serviceName are set at creation
// and never again. Two reasons: the API refuses to change the last three, so an
// update that carried them would fail for good as soon as a spec field behind
// them changed; and replicas belongs to whoever operates the cluster, who may
// scale a Dolt to zero on purpose, which a reconciler that wrote
// replicas: 1 back every few seconds would undo.
//
// The pod template is written only when its hash differs from the one the
// StatefulSet carries, so a reconciliation that changes nothing writes nothing.
func applyStatefulSet(ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object, desired *appsv1.StatefulSet) error {
	hash := hashOf(desired.Spec.Template)
	if desired.Annotations == nil {
		desired.Annotations = map[string]string{}
	}
	desired.Annotations[AnnotationSpecHash] = hash

	existing := &appsv1.StatefulSet{}
	err := c.Get(ctx, types.NamespacedName{Namespace: desired.Namespace, Name: desired.Name}, existing)
	if apierrors.IsNotFound(err) {
		if err := controllerutil.SetControllerReference(owner, desired, scheme); err != nil {
			return err
		}
		return c.Create(ctx, desired)
	}
	if err != nil {
		return err
	}
	if !metav1.IsControlledBy(existing, owner) {
		return fmt.Errorf("a StatefulSet named %s already exists and is not controlled by %s", existing.Name, owner.GetName())
	}
	if existing.Annotations[AnnotationSpecHash] == hash {
		return nil
	}
	existing.Spec.Template = desired.Spec.Template
	if existing.Annotations == nil {
		existing.Annotations = map[string]string{}
	}
	existing.Annotations[AnnotationSpecHash] = hash
	for k, v := range desired.Labels {
		if existing.Labels == nil {
			existing.Labels = map[string]string{}
		}
		existing.Labels[k] = v
	}
	return c.Update(ctx, existing)
}

// upsert creates or updates obj with the given mutation and makes owner its
// controller. mutate must set only the fields the operator owns.
func upsert(ctx context.Context, c client.Client, scheme *runtime.Scheme, owner, obj client.Object, mutate func()) error {
	_, err := controllerutil.CreateOrUpdate(ctx, c, obj, func() error {
		mutate()
		return controllerutil.SetControllerReference(owner, obj, scheme)
	})
	return err
}

// ownsStatefulSet tells whether the named StatefulSet exists and is controlled
// by owner: the object already carries its namespace's resources.
func ownsStatefulSet(ctx context.Context, c client.Client, owner client.Object, name string) bool {
	sts := &appsv1.StatefulSet{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: owner.GetNamespace(), Name: name}, sts); err != nil {
		return false
	}
	return metav1.IsControlledBy(sts, owner)
}
