package argocd

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	testclient "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	argoproj "github.com/redhat-developer/gitops-operator/argocd-operator/api/v1beta1"
	"github.com/redhat-developer/gitops-operator/argocd-operator/common"
)

func imageUpdaterRBACInstance(namespace string) *argoproj.ArgoCD {
	return makeTestArgoCDInNamespace(namespace, func(cr *argoproj.ArgoCD) { cr.Spec.ImageUpdater.Enabled = true })
}

func imageUpdaterRBACReconciler(hooks interceptor.Funcs, objects ...client.Object) *ReconcileArgoCD {
	scheme := makeTestReconcilerScheme(argoproj.AddToScheme)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithInterceptorFuncs(hooks).Build()
	r := makeTestReconciler(cl, scheme, testclient.NewSimpleClientset())
	r.ManagedNamespaces = &corev1.NamespaceList{}
	return r
}

func reconcileImageUpdaterTestNamespace(r *ReconcileArgoCD, cr *argoproj.ArgoCD, namespace string) error {
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: imageUpdaterNamespaceSubject(cr).Name, Namespace: cr.Namespace}}
	_, err := r.reconcileImageUpdaterRBAC(cr, sa, namespace, []string{namespace})
	return err
}

func legacyImageUpdaterRBAC(cr *argoproj.ArgoCD, namespace string) (*rbacv1.Role, *rbacv1.RoleBinding) {
	role := newRoleForApplicationSourceNamespaces(namespace, policyRuleForRoleManagerRoleForImageUpdaterController(), cr)
	role.Labels[imageUpdaterManagedNamespaceLabel] = "true"
	role.Labels[imageUpdaterOwnerNamespaceLabel] = cr.Namespace
	rb := newRoleBindingForSupportNamespaces(cr, namespace)
	rb.Labels[imageUpdaterManagedNamespaceLabel] = "true"
	rb.RoleRef = rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name}
	rb.Subjects = []rbacv1.Subject{imageUpdaterNamespaceSubject(cr)}
	return role, rb
}

func requireImageUpdaterNamespaceGrant(t *testing.T, r *ReconcileArgoCD, cr *argoproj.ArgoCD, namespace string) {
	t.Helper()
	key := types.NamespacedName{Name: imageUpdaterNamespaceRBACName(namespace, cr), Namespace: namespace}
	role, rb := &rbacv1.Role{}, &rbacv1.RoleBinding{}
	require.NoError(t, r.Get(context.Background(), key, role))
	require.NoError(t, r.Get(context.Background(), key, rb))
	require.Equal(t, policyRuleForRoleManagerRoleForImageUpdaterController(), role.Rules)
	require.Equal(t, rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name}, rb.RoleRef)
	require.Equal(t, []rbacv1.Subject{imageUpdaterNamespaceSubject(cr)}, rb.Subjects)
}

func TestImageUpdaterNamespaceRBACNames(t *testing.T) {
	a, b := imageUpdaterRBACInstance("instance-a"), imageUpdaterRBACInstance("instance-b")
	for _, name := range []string{"argocd", strings.Repeat("a", 63)} {
		a.Name, b.Name = name, name
		target := strings.Repeat("t", 63)
		x, y := imageUpdaterNamespaceRBACName(target, a), imageUpdaterNamespaceRBACName(target, b)
		require.NotEqual(t, x, y)
		require.LessOrEqual(t, len(x), 63)
		require.Equal(t, x, imageUpdaterNamespaceRBACName(target, a))
		require.NotEqual(t, getRoleBindingNameForSourceNamespaces(a.Name, target), x)
		require.NotEqual(t, getResourceNameForApplicationSetSourceNamespaces(a), x)
	}
}

func TestImageUpdaterRBACOverlappingControllers(t *testing.T) {
	for _, overlap := range []bool{false, true} {
		t.Run(fmt.Sprintf("source namespaces overlap=%t", overlap), func(t *testing.T) {
			const target = "team-b"
			cr := imageUpdaterRBACInstance("instance-a")
			t.Setenv("ARGOCD_CLUSTER_CONFIG_NAMESPACES", cr.Namespace)
			if overlap {
				cr.Spec.SourceNamespaces = []string{target}
				cr.Spec.ApplicationSet = &argoproj.ArgoCDApplicationSet{SourceNamespaces: []string{target}}
			}
			deletes := 0
			r := imageUpdaterRBACReconciler(interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if obj.GetNamespace() == target {
					deletes++
				}
				return c.Delete(ctx, obj, opts...)
			}}, cr, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: target}})
			cycle := func() {
				t.Helper()
				// Use the production order, including orphan discovery and cleanup.
				require.NoError(t, r.restoreTrackingLabelsForOrphanedNamespaces(context.Background(), cr))
				require.NoError(t, r.setManagedSourceNamespaces(cr))
				require.NoError(t, r.reconcileRoleForApplicationSourceNamespaces(common.ArgoCDServerComponent, policyRuleForServerApplicationSourceNamespaces(), cr))
				require.NoError(t, r.removeUnmanagedSourceNamespaceResources(cr))
				require.NoError(t, r.reconcileRoleBinding(common.ArgoCDServerComponent, policyRuleForServerApplicationSourceNamespaces(), cr))
				require.NoError(t, r.reconcileApplicationSetSourceNamespacesResources(cr))
				require.NoError(t, reconcileImageUpdaterTestNamespace(r, cr, target))
			}
			for range 3 {
				cycle()
				requireImageUpdaterNamespaceGrant(t, r, cr, target)
				if overlap {
					role, rb := &rbacv1.Role{}, &rbacv1.RoleBinding{}
					require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: getRoleNameForApplicationSourceNamespaces(target, cr), Namespace: target}, role))
					require.Equal(t, append(policyRuleForServerApplicationSourceNamespaces(), policyRuleForServerApplicationSetSourceNamespaces()...), role.Rules)
					require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: getRoleBindingNameForSourceNamespaces(cr.Name, target), Namespace: target}, rb))
					require.Len(t, rb.Subjects, 2)
					require.Equal(t, getServiceAccountName(cr.Name, common.ArgoCDServerComponent), rb.Subjects[0].Name)
					require.Equal(t, getServiceAccountName(cr.Name, common.ArgoCDApplicationControllerComponent), rb.Subjects[1].Name)
					require.Equal(t, role.Name, rb.RoleRef.Name)
					key := types.NamespacedName{Name: getResourceNameForApplicationSetSourceNamespaces(cr), Namespace: target}
					require.NoError(t, r.Get(context.Background(), key, role))
					require.Equal(t, policyRuleForApplicationSetController(), role.Rules)
					require.NoError(t, r.Get(context.Background(), key, rb))
					require.Equal(t, getServiceAccountName(cr.Name, "applicationset-controller"), rb.Subjects[0].Name)
				} else {
					ns := &corev1.Namespace{}
					require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: target}, ns))
					require.NotContains(t, ns.Labels, common.ArgoCDManagedByClusterArgoCDLabel)
				}
			}
			require.Zero(t, deletes, "RBAC must not be deleted and recreated during reconciliation")
			if overlap {
				// Dropping only the Image Updater scope must preserve both other controllers.
				require.NoError(t, r.pruneImageUpdaterNamespaceRBAC(cr, map[string]any{}))
				for _, name := range []string{getRoleNameForApplicationSourceNamespaces(target, cr), getResourceNameForApplicationSetSourceNamespaces(cr)} {
					require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: name, Namespace: target}, &rbacv1.Role{}))
				}
				cycle()
				// Dropping only the application scope must preserve Image Updater.
				cr.Spec.SourceNamespaces = nil
				cycle()
				requireImageUpdaterNamespaceGrant(t, r, cr, target)
				err := r.Get(context.Background(), types.NamespacedName{Name: getRoleNameForApplicationSourceNamespaces(target, cr), Namespace: target}, &rbacv1.Role{})
				require.True(t, errors.IsNotFound(err))
			}
		})
	}
}

func TestImageUpdaterRBACSameNamedInstancesShareNamespace(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		t.Run(fmt.Sprintf("reverse order=%t", reverse), func(t *testing.T) {
			a, b := imageUpdaterRBACInstance("instance-a"), imageUpdaterRBACInstance("instance-b")
			t.Setenv("ARGOCD_CLUSTER_CONFIG_NAMESPACES", "instance-a,instance-b")
			const target = "shared"
			r := imageUpdaterRBACReconciler(interceptor.Funcs{}, a, b, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: target}})
			instances := []*argoproj.ArgoCD{a, b}
			if reverse {
				instances = []*argoproj.ArgoCD{b, a}
			}
			for range 3 {
				for _, cr := range instances {
					require.NoError(t, reconcileImageUpdaterTestNamespace(r, cr, target))
				}
				for _, cr := range instances {
					requireImageUpdaterNamespaceGrant(t, r, cr, target)
				}
			}
			// Stop after the Role write on the next pass, before writing its binding.
			_, err := r.reconcileImageUpdaterRoleForNamespace(target, a, policyRuleForRoleManagerRoleForImageUpdaterController())
			require.NoError(t, err)
			require.NoError(t, r.pruneImageUpdaterNamespaceRBAC(a, map[string]any{}))
			requireImageUpdaterNamespaceGrant(t, r, b, target)
			require.NoError(t, r.pruneImageUpdaterNamespaceRBAC(b, map[string]any{}))
			for _, cr := range instances {
				key := types.NamespacedName{Name: imageUpdaterNamespaceRBACName(target, cr), Namespace: target}
				require.True(t, errors.IsNotFound(r.Get(context.Background(), key, &rbacv1.Role{})))
				require.True(t, errors.IsNotFound(r.Get(context.Background(), key, &rbacv1.RoleBinding{})))
			}
		})
	}
}

func TestImageUpdaterRBACMigrationPreservesLegacyUntilReplacement(t *testing.T) {
	for _, marked := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy marked=%t", marked), func(t *testing.T) {
			cr := imageUpdaterRBACInstance("instance-a")
			t.Setenv("ARGOCD_CLUSTER_CONFIG_NAMESPACES", cr.Namespace)
			const target = "shared"
			role, rb := legacyImageUpdaterRBAC(cr, target)
			if !marked {
				delete(role.Labels, imageUpdaterManagedNamespaceLabel)
				delete(role.Labels, imageUpdaterOwnerNamespaceLabel)
				delete(rb.Labels, imageUpdaterManagedNamespaceLabel)
			}
			failBinding := true
			r := imageUpdaterRBACReconciler(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*rbacv1.RoleBinding); ok && obj.GetName() == imageUpdaterNamespaceRBACName(target, cr) && failBinding {
					return fmt.Errorf("interrupted before replacement binding")
				}
				return c.Create(ctx, obj, opts...)
			}}, cr, role, rb, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: target}})
			require.ErrorContains(t, reconcileImageUpdaterTestNamespace(r, cr, target), "interrupted")
			require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(role), &rbacv1.Role{}))
			require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(rb), &rbacv1.RoleBinding{}))
			failBinding = false
			require.NoError(t, reconcileImageUpdaterTestNamespace(r, cr, target))
			requireImageUpdaterNamespaceGrant(t, r, cr, target)
			require.True(t, errors.IsNotFound(r.Get(context.Background(), client.ObjectKeyFromObject(role), &rbacv1.Role{})))
			require.True(t, errors.IsNotFound(r.Get(context.Background(), client.ObjectKeyFromObject(rb), &rbacv1.RoleBinding{})))
			require.NoError(t, reconcileImageUpdaterTestNamespace(r, cr, target))
		})
	}
}

func TestImageUpdaterRBACLegacyConflictingOwnership(t *testing.T) {
	a, b := imageUpdaterRBACInstance("instance-a"), imageUpdaterRBACInstance("instance-b")
	t.Setenv("ARGOCD_CLUSTER_CONFIG_NAMESPACES", "instance-a,instance-b")
	const target = "shared"
	role, rb := legacyImageUpdaterRBAC(a, target)
	rb.Subjects = []rbacv1.Subject{imageUpdaterNamespaceSubject(b)}
	r := imageUpdaterRBACReconciler(interceptor.Funcs{}, a, b, role, rb, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: target}})
	require.NoError(t, r.pruneImageUpdaterNamespaceRBAC(a, map[string]any{}))
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(role), &rbacv1.Role{}))
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(rb), &rbacv1.RoleBinding{}))
	require.NoError(t, reconcileImageUpdaterTestNamespace(r, b, target))
	requireImageUpdaterNamespaceGrant(t, r, b, target)
	require.True(t, errors.IsNotFound(r.Get(context.Background(), client.ObjectKeyFromObject(role), &rbacv1.Role{})))
	require.True(t, errors.IsNotFound(r.Get(context.Background(), client.ObjectKeyFromObject(rb), &rbacv1.RoleBinding{})))
}

func TestImageUpdaterRBACLegacyApplicationOwnership(t *testing.T) {
	for _, hasBinding := range []bool{false, true} {
		t.Run(fmt.Sprintf("application binding exists=%t", hasBinding), func(t *testing.T) {
			cr := imageUpdaterRBACInstance("instance-a")
			t.Setenv("ARGOCD_CLUSTER_CONFIG_NAMESPACES", cr.Namespace)
			const target = "shared"
			cr.Spec.SourceNamespaces = []string{target}
			role, rb := legacyImageUpdaterRBAC(cr, target)
			// Source reconciliation can leave stale Image Updater ownership labels.
			role.Rules = policyRuleForServerApplicationSourceNamespaces()
			rb.Subjects = []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Namespace: cr.Namespace, Name: getServiceAccountName(cr.Name, common.ArgoCDServerComponent)}}
			objects := []client.Object{cr, role, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: target}}}
			if hasBinding {
				objects = append(objects, rb)
			}
			r := imageUpdaterRBACReconciler(interceptor.Funcs{}, objects...)
			require.NoError(t, reconcileImageUpdaterTestNamespace(r, cr, target))
			requireImageUpdaterNamespaceGrant(t, r, cr, target)
			actual := &rbacv1.Role{}
			require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(role), actual))
			require.Equal(t, role.Rules, actual.Rules)
			if hasBinding {
				actualBinding := &rbacv1.RoleBinding{}
				require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(rb), actualBinding))
				require.Equal(t, rb.Subjects, actualBinding.Subjects)
			}
		})
	}
}

func TestImageUpdaterRBACCleanupProtectsAllReferences(t *testing.T) {
	for _, mixedBinding := range []bool{false, true} {
		t.Run(fmt.Sprintf("mixed subjects=%t", mixedBinding), func(t *testing.T) {
			cr := imageUpdaterRBACInstance("instance-a")
			role, rb := legacyImageUpdaterRBAC(cr, "shared")
			delete(role.Labels, imageUpdaterOwnerNamespaceLabel)
			other := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Namespace: "instance-b", Name: "other-controller"}
			foreign := rb.DeepCopy()
			foreign.Name = "unlabelled-binding"
			foreign.Labels = nil
			foreign.Subjects = []rbacv1.Subject{other}
			objects := []client.Object{cr, role, rb}
			if mixedBinding {
				rb.Subjects = append(rb.Subjects, other)
			} else {
				objects = append(objects, foreign)
			}
			r := imageUpdaterRBACReconciler(interceptor.Funcs{}, objects...)
			require.NoError(t, r.pruneImageUpdaterNamespaceRBAC(cr, map[string]any{}))
			require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(role), &rbacv1.Role{}))
			remaining := &rbacv1.RoleBinding{}
			key := client.ObjectKeyFromObject(foreign)
			if mixedBinding {
				key = client.ObjectKeyFromObject(rb)
			}
			require.NoError(t, r.Get(context.Background(), key, remaining))
			require.Equal(t, []rbacv1.Subject{other}, remaining.Subjects)
			// Once the other reference goes away, retry removes the confirmed orphan.
			require.NoError(t, r.Delete(context.Background(), remaining))
			require.NoError(t, r.pruneImageUpdaterNamespaceRBAC(cr, map[string]any{}))
			require.True(t, errors.IsNotFound(r.Get(context.Background(), client.ObjectKeyFromObject(role), &rbacv1.Role{})))
		})
	}
}

func TestImageUpdaterRBACMigrationRetriesBindingDeletion(t *testing.T) {
	cr := imageUpdaterRBACInstance("instance-a")
	t.Setenv("ARGOCD_CLUSTER_CONFIG_NAMESPACES", cr.Namespace)
	const target = "shared"
	role, rb := legacyImageUpdaterRBAC(cr, target)
	failDelete := true
	r := imageUpdaterRBACReconciler(interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
		if _, ok := obj.(*rbacv1.RoleBinding); ok && obj.GetName() == rb.Name && failDelete {
			return fmt.Errorf("interrupted deleting legacy binding")
		}
		return c.Delete(ctx, obj, opts...)
	}}, cr, role, rb, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: target}})
	require.ErrorContains(t, reconcileImageUpdaterTestNamespace(r, cr, target), "interrupted")
	// Access is already provided by the replacement throughout the retry.
	requireImageUpdaterNamespaceGrant(t, r, cr, target)
	require.True(t, errors.IsNotFound(r.Get(context.Background(), client.ObjectKeyFromObject(role), &rbacv1.Role{})))
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(rb), &rbacv1.RoleBinding{}))
	failDelete = false
	require.NoError(t, reconcileImageUpdaterTestNamespace(r, cr, target))
	require.True(t, errors.IsNotFound(r.Get(context.Background(), client.ObjectKeyFromObject(rb), &rbacv1.RoleBinding{})))
}

func TestImageUpdaterRBACLegacyOrphansAndPendingApplications(t *testing.T) {
	for _, state := range []string{"confirmed orphan", "unknown owner", "other instance application pending"} {
		t.Run(state, func(t *testing.T) {
			a, b := imageUpdaterRBACInstance("instance-a"), imageUpdaterRBACInstance("instance-b")
			t.Setenv("ARGOCD_CLUSTER_CONFIG_NAMESPACES", "instance-a,instance-b")
			const target = "shared"
			role, _ := legacyImageUpdaterRBAC(a, target)
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: target}}
			if state == "unknown owner" {
				delete(role.Labels, imageUpdaterOwnerNamespaceLabel)
			}
			if state == "other instance application pending" {
				b.Spec.SourceNamespaces = []string{target}
				ns.Labels = map[string]string{common.ArgoCDManagedByClusterArgoCDLabel: b.Namespace}
			}
			r := imageUpdaterRBACReconciler(interceptor.Funcs{}, a, b, role, ns)
			require.NoError(t, r.pruneImageUpdaterNamespaceRBAC(a, map[string]any{}))
			err := r.Get(context.Background(), client.ObjectKeyFromObject(role), &rbacv1.Role{})
			if state == "confirmed orphan" {
				require.True(t, errors.IsNotFound(err))
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestImageUpdaterRBACMigrationRetainsApplicationGrant(t *testing.T) {
	cr := imageUpdaterRBACInstance("instance-a")
	t.Setenv("ARGOCD_CLUSTER_CONFIG_NAMESPACES", cr.Namespace)
	const target = "shared"
	cr.Spec.SourceNamespaces = []string{target}
	role, rb := legacyImageUpdaterRBAC(cr, target)
	server := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Namespace: cr.Namespace, Name: getServiceAccountName(cr.Name, common.ArgoCDServerComponent)}
	rb.Subjects = append(rb.Subjects, server)
	r := imageUpdaterRBACReconciler(interceptor.Funcs{}, cr, role, rb, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: target}})
	require.NoError(t, reconcileImageUpdaterTestNamespace(r, cr, target))
	requireImageUpdaterNamespaceGrant(t, r, cr, target)
	remaining := &rbacv1.RoleBinding{}
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(rb), remaining))
	require.Equal(t, []rbacv1.Subject{server}, remaining.Subjects)
	require.Equal(t, rb.RoleRef, remaining.RoleRef)
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(role), &rbacv1.Role{}))
}

func TestImageUpdaterRBACFirstUpgradeReconcile(t *testing.T) {
	previousAPI := imageUpdaterAPIFound
	imageUpdaterAPIFound = true
	t.Cleanup(func() { imageUpdaterAPIFound = previousAPI })
	t.Setenv("ARGOCD_CLUSTER_CONFIG_NAMESPACES", "instance-a,instance-b")
	for _, overlap := range []bool{false, true} {
		for _, foreignOwner := range []bool{false, true} {
			t.Run(fmt.Sprintf("source overlap=%t/foreign owner=%t", overlap, foreignOwner), func(t *testing.T) {
				const target = "shared"
				cr := imageUpdaterRBACInstance("instance-a")
				if overlap {
					cr.Spec.SourceNamespaces = []string{target}
				}
				owner := cr
				objects := []client.Object{cr, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: cr.Namespace}}}
				if foreignOwner {
					owner = imageUpdaterRBACInstance("instance-b")
					objects = append(objects, owner)
					cr.Spec.ImageUpdater.Enabled = false
				}
				owner.Spec.ImageUpdater.Env = []corev1.EnvVar{{Name: "IMAGE_UPDATER_WATCH_NAMESPACES", Value: target}}
				role, rb := legacyImageUpdaterRBAC(cr, target)
				rb.Subjects = []rbacv1.Subject{imageUpdaterNamespaceSubject(owner)}
				if overlap {
					// These objects can predate the Image Updater marker entirely.
					delete(role.Labels, imageUpdaterManagedNamespaceLabel)
					delete(role.Labels, imageUpdaterOwnerNamespaceLabel)
					delete(rb.Labels, imageUpdaterManagedNamespaceLabel)
				}
				objects = append(objects, role, rb, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
					Name: target, Labels: map[string]string{common.ArgoCDManagedByClusterArgoCDLabel: cr.Namespace},
				}})
				failBinding := true
				createErr := fmt.Errorf("replacement binding temporarily unavailable")
				stopAfterRBAC := fmt.Errorf("stop at certificate/secret reconciliation")
				legacyMutations := 0
				newKey := types.NamespacedName{Name: imageUpdaterNamespaceRBACName(target, owner), Namespace: target}
				checkReplacement := func(ctx context.Context, c client.WithWatch, obj client.Object) {
					if obj.GetNamespace() != target || (obj.GetName() != role.Name && obj.GetName() != rb.Name) {
						return
					}
					legacyMutations++
					// Check at every destructive write, not just the final state:
					// delete/recreate within one reconcile would otherwise pass.
					replacementRole, replacementBinding := &rbacv1.Role{}, &rbacv1.RoleBinding{}
					require.NoError(t, c.Get(ctx, newKey, replacementRole), "legacy Role changed before replacement")
					require.NoError(t, c.Get(ctx, newKey, replacementBinding), "legacy binding changed before replacement")
					require.Equal(t, policyRuleForRoleManagerRoleForImageUpdaterController(), replacementRole.Rules)
					require.Equal(t, []rbacv1.Subject{imageUpdaterNamespaceSubject(owner)}, replacementBinding.Subjects)
					require.Equal(t, rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: newKey.Name}, replacementBinding.RoleRef)
				}
				r := imageUpdaterRBACReconciler(interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if _, ok := obj.(*rbacv1.RoleBinding); ok && obj.GetName() == newKey.Name && failBinding {
							return createErr
						}
						// Exercise the real entry point through source RBAC, then stop
						// before unrelated workloads and the normal Image Updater pass.
						if _, ok := obj.(*corev1.Secret); ok {
							return stopAfterRBAC
						}
						return c.Create(ctx, obj, opts...)
					},
					Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						checkReplacement(ctx, c, obj)
						return c.Update(ctx, obj, opts...)
					},
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						checkReplacement(ctx, c, obj)
						return c.Delete(ctx, obj, opts...)
					},
				}, objects...)
				request := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cr)}
				_, _, _, err := r.internalReconcile(context.Background(), request)
				require.ErrorIs(t, err, createErr)
				require.Zero(t, legacyMutations, "a failed migration must stop source reconciliation")
				require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(role), &rbacv1.Role{}))
				require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(rb), &rbacv1.RoleBinding{}))
				failBinding = false
				_, _, _, err = r.internalReconcile(context.Background(), request)
				require.ErrorIs(t, err, stopAfterRBAC)
				require.Positive(t, legacyMutations)
				requireImageUpdaterNamespaceGrant(t, r, owner, target)
				if overlap {
					appRole, appBinding := &rbacv1.Role{}, &rbacv1.RoleBinding{}
					require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(role), appRole))
					require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(rb), appBinding))
					require.Equal(t, policyRuleForServerApplicationSourceNamespaces(), appRole.Rules)
					require.Equal(t, getServiceAccountName(cr.Name, common.ArgoCDServerComponent), appBinding.Subjects[0].Name)
				} else {
					require.True(t, errors.IsNotFound(r.Get(context.Background(), client.ObjectKeyFromObject(role), &rbacv1.Role{})))
					require.True(t, errors.IsNotFound(r.Get(context.Background(), client.ObjectKeyFromObject(rb), &rbacv1.RoleBinding{})))
				}
			})
		}
	}
}

func TestImageUpdaterRBACUpgradeMigrationRespectsScope(t *testing.T) {
	previousAPI := imageUpdaterAPIFound
	imageUpdaterAPIFound = true
	t.Cleanup(func() { imageUpdaterAPIFound = previousAPI })
	t.Setenv(common.EnableManagedNamespace, "true")
	for _, tc := range []struct {
		name, watch                string
		cluster, label, management bool
		disabled, wantMigration    bool
	}{
		{name: "cluster list", watch: "team-*", cluster: true, wantMigration: true},
		{name: "namespace label consent", watch: "team-*", label: true, wantMigration: true},
		{name: "NamespaceManagement consent", watch: "team-*", management: true, wantMigration: true},
		{name: "consent removed", watch: "team-*"},
		{name: "scope removed", watch: "other", cluster: true},
		{name: "namespace fallback", cluster: true},
		{name: "unapproved cluster scope", watch: "*", label: true},
		{name: "invalid mixed wildcard", watch: "*,team-a", cluster: true},
		{name: "disabled", watch: "team-*", cluster: true, disabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const target = "team-a"
			cr := imageUpdaterRBACInstance("instance-a")
			cr.Spec.ImageUpdater.Enabled = !tc.disabled
			cr.Spec.ImageUpdater.Env = []corev1.EnvVar{{Name: "IMAGE_UPDATER_WATCH_NAMESPACES", Value: tc.watch}}
			t.Setenv("ARGOCD_CLUSTER_CONFIG_NAMESPACES", "")
			if tc.cluster {
				t.Setenv("ARGOCD_CLUSTER_CONFIG_NAMESPACES", cr.Namespace)
			}
			role, rb := legacyImageUpdaterRBAC(cr, target)
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: target}}
			if tc.label {
				ns.Labels = map[string]string{common.ArgoCDManagedByLabel: cr.Namespace}
			}
			objects := []client.Object{cr, role, rb, ns}
			if tc.management {
				cr.Spec.NamespaceManagement = []argoproj.ManagedNamespaces{{Name: "team-*", AllowManagedBy: true}}
				objects = append(objects, &argoproj.NamespaceManagement{
					ObjectMeta: metav1.ObjectMeta{Name: "consent", Namespace: target},
					Spec:       argoproj.NamespaceManagementSpec{ManagedBy: cr.Namespace},
				})
			}
			r := imageUpdaterRBACReconciler(interceptor.Funcs{}, objects...)
			// The early pass must not trust a namespace set left by another reconcile.
			r.ManagedNamespaces = &corev1.NamespaceList{Items: []corev1.Namespace{*ns}}
			require.NoError(t, r.prepareImageUpdaterNamespaceRBACMigration(cr))
			if tc.wantMigration {
				requireImageUpdaterNamespaceGrant(t, r, cr, target)
			} else {
				key := types.NamespacedName{Name: imageUpdaterNamespaceRBACName(target, cr), Namespace: target}
				require.True(t, errors.IsNotFound(r.Get(context.Background(), key, &rbacv1.Role{})))
				require.True(t, errors.IsNotFound(r.Get(context.Background(), key, &rbacv1.RoleBinding{})))
			}
		})
	}
}
