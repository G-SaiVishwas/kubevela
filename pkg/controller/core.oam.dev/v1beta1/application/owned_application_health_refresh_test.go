/*
Copyright 2026 The KubeVela Authors.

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

package application

import (
	"context"
	"fmt"
	"path/filepath"
	sysruntime "runtime"
	"strings"

	wfTypesv1alpha1 "github.com/kubevela/pkg/apis/oam/v1alpha1"
	testdef "github.com/kubevela/pkg/util/test/definition"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/oam-dev/kubevela/apis/core.oam.dev/common"
	"github.com/oam-dev/kubevela/apis/core.oam.dev/v1beta1"
	"github.com/oam-dev/kubevela/pkg/oam/util"
)

// Regression test for https://github.com/kubevela/kubevela/issues/7704.
//
// A crate or addon component renders an Application into vela-system, while the
// installer can live in another namespace. After the workflow finishes, the
// health check looked the rendered Application up in the installer's namespace,
// missed it in the resource tracker, and kept the status recorded while the
// workflow ran. So after an upgrade the installer kept the old Ready count.
var _ = Describe("Health of a component that owns an Application in vela-system", func() {
	ctx := context.Background()

	// expectFollowsOwned installs the component from ns, as changed by edit, and
	// expects its health to follow the Applications it owns in ownedIn.
	// cacheIn is the namespace of each cache service.
	expectFollowsOwned := func(ns string, ownedIn, cacheIn []string, edit func(app *v1beta1.Application)) {
		_, file, _, _ := sysruntime.Caller(0)
		for _, def := range []string{"crate", "deploy", "k8s-objects"} {
			Expect(testdef.InstallDefinitionFromYAML(ctx, k8sClient, filepath.Join(file, "../../../../../../charts/vela-core/definitions", def+".yaml"), func(s string) string {
				return strings.ReplaceAll(s, `{{ include "systemDefinitionNamespace" . }}`, "vela-system")
			})).Should(SatisfyAny(Succeed(), &util.AlreadyExistMatcher{}))
		}

		// Keep the shipped crate health and status policies, but render a fixed
		// Application in vela-system so the test needs no crate registry.
		cd := &v1beta1.ComponentDefinition{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "crate", Namespace: "vela-system"}, cd)).Should(Succeed())
		cd.Name = "owned-app-health-crate"
		cd.ResourceVersion = ""
		cd.UID = ""
		cd.Spec.Schematic.CUE.Template = `
output: {
	apiVersion: "core.oam.dev/v1beta1"
	kind:       "Application"
	metadata: {
		name:      context.appNamespace + "-owned"
		namespace: "vela-system"
		annotations: v: *"" | string
		if parameter.version != _|_ {
			annotations: v: parameter.version
		}
	}
	spec: components: [{
		name: "c1"
		type: "k8s-objects"
		properties: objects: []
	}]
}
parameter: version?: string
`
		Expect(k8sClient.Create(ctx, cd)).Should(SatisfyAny(Succeed(), &util.AlreadyExistMatcher{}))

		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).Should(Succeed())
		app := &v1beta1.Application{
			ObjectMeta: metav1.ObjectMeta{Name: "installer", Namespace: ns},
			Spec: v1beta1.ApplicationSpec{Components: []common.ApplicationComponent{{
				Name: "cache", Type: "owned-app-health-crate",
				Properties: &runtime.RawExtension{Raw: []byte(`{"version":"1.0.0"}`)},
			}}},
		}
		edit(app)
		Expect(k8sClient.Create(ctx, app)).Should(Succeed())

		reconcileUntilDone := func() *v1beta1.Application {
			var got *v1beta1.Application
			Eventually(func() common.ApplicationPhase {
				_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(app)})
				Expect(err).ToNot(HaveOccurred())
				got = &v1beta1.Application{}
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(app), got)).Should(Succeed())
				return got.Status.Phase
			}, "30s", "200ms").Should(Equal(common.ApplicationRunning))
			return got
		}
		messages := func(a *v1beta1.Application) sets.Set[string] {
			out := sets.New[string]()
			for _, svc := range a.Status.Services {
				Expect(svc.Healthy).Should(BeTrue())
				if svc.Name == "cache" {
					out.Insert(svc.Namespace + "=" + svc.Message)
				}
			}
			return out
		}

		setOwnedServices := func(ownedNs string, names ...string) {
			owned := &unstructured.Unstructured{}
			owned.SetAPIVersion("core.oam.dev/v1beta1")
			owned.SetKind("Application")
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: ns + "-owned", Namespace: ownedNs}, owned)).Should(Succeed())
			services := make([]interface{}, 0, len(names))
			for _, n := range names {
				services = append(services, map[string]interface{}{"name": n, "healthy": true})
			}
			Expect(unstructured.SetNestedField(owned.Object, "running", "status", "status")).Should(Succeed())
			Expect(unstructured.SetNestedSlice(owned.Object, services, "status", "services")).Should(Succeed())
			Expect(k8sClient.Status().Update(ctx, owned)).Should(Succeed())
		}

		// The step waits for the owned Application to be healthy, so give it a status.
		for _, ownedNs := range ownedIn {
			Eventually(func() error {
				_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(app)})
				Expect(err).ToNot(HaveOccurred())
				return k8sClient.Get(ctx, client.ObjectKey{Name: ns + "-owned", Namespace: ownedNs}, &v1beta1.Application{})
			}, "30s", "200ms").Should(Succeed())
			setOwnedServices(ownedNs, "a", "b", "c")
		}
		ready := func(msg string, namespaces ...string) sets.Set[string] {
			out := sets.New[string]()
			for _, n := range namespaces {
				out.Insert(n + "=" + msg)
			}
			return out
		}
		Expect(messages(reconcileUntilDone())).Should(Equal(ready("Ready:3/3", cacheIn...)))

		// Upgrade the installer so its workflow runs again and patches the owned Application.
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(app), app)).Should(Succeed())
		app.Spec.Components[0].Properties = &runtime.RawExtension{Raw: []byte(`{"version":"1.1.0"}`)}
		Expect(k8sClient.Update(ctx, app)).Should(Succeed())
		reconcileUntilDone()

		// Each owned Application now reports another number of components.
		setOwnedServices(ownedIn[0], "a")
		want := ready("Ready:1/1", cacheIn...)
		if len(ownedIn) > 1 {
			setOwnedServices(ownedIn[1], "a", "b")
			want = sets.New(ownedIn[0]+"=Ready:1/1", ownedIn[1]+"=Ready:2/2")
		}
		Expect(messages(reconcileUntilDone())).Should(Equal(want))
	}

	// placeInto adds a topology policy for each namespace, in the local cluster.
	placeInto := func(app *v1beta1.Application, namespaces ...string) {
		for i, ns := range namespaces {
			app.Spec.Policies = append(app.Spec.Policies, v1beta1.AppPolicy{
				Name: fmt.Sprintf("place-%d", i), Type: "topology",
				Properties: util.Object2RawExtension(map[string]interface{}{"clusters": []string{"local"}, "namespace": ns}),
			})
		}
	}
	// deployTogether deploys both placements in one step. By default each
	// topology policy gets a deploy step of its own.
	deployTogether := func(app *v1beta1.Application) {
		app.Spec.Workflow = &v1beta1.Workflow{Steps: []wfTypesv1alpha1.WorkflowStep{{WorkflowStepBase: wfTypesv1alpha1.WorkflowStepBase{
			Name: "deploy", Type: "deploy", Properties: util.Object2RawExtension(map[string]interface{}{"policies": []string{"place-0", "place-1"}}),
		}}}}
	}

	It("follows the owned Application after an upgrade", func() {
		expectFollowsOwned("owned-app-health", []string{"vela-system"}, []string{"owned-app-health"}, func(*v1beta1.Application) {})
	})

	It("follows the owned Application when a trait writes into the installer's namespace", func() {
		td := &v1beta1.TraitDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: "owned-app-health-configmap", Namespace: "vela-system"},
			Spec: v1beta1.TraitDefinitionSpec{
				AppliesToWorkloads: []string{"*"},
				Schematic: &common.Schematic{CUE: &common.CUE{Template: `
outputs: config: {
	apiVersion: "v1"
	kind:       "ConfigMap"
	metadata: name: context.name
	data: key: "value"
}
parameter: {}
`}},
			},
		}
		Expect(k8sClient.Create(ctx, td)).Should(SatisfyAny(Succeed(), &util.AlreadyExistMatcher{}))

		const ns = "owned-app-health-mixed"
		expectFollowsOwned(ns, []string{"vela-system"}, []string{ns}, func(app *v1beta1.Application) {
			app.Spec.Components[0].Traits = []common.ApplicationTrait{{Type: td.Name}}
		})
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "cache", Namespace: ns}, &corev1.ConfigMap{})).Should(Succeed())
	})

	It("follows each owned Application when placed into the installer's and another namespace", func() {
		const ns, other = "owned-app-health-placed", "owned-app-health-placed-other"
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: other}})).Should(Succeed())
		expectFollowsOwned(ns, []string{ns, other}, []string{ns, other}, func(app *v1beta1.Application) {
			placeInto(app, ns, other)
			deployTogether(app)
			// Deployed only once the health check finds the component it depends on.
			app.Spec.Components = append(app.Spec.Components, common.ApplicationComponent{
				Name: "dependent", Type: "k8s-objects", DependsOn: []string{"cache"},
				Properties: &runtime.RawExtension{Raw: []byte(`{"objects":[{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"dependent"}}]}`)},
			})
		})
	})

	It("follows the owned Application when another placement is the namespace its template sets", func() {
		expectFollowsOwned("owned-app-health-shared", []string{"vela-system"}, []string{"owned-app-health-shared", "vela-system"}, func(app *v1beta1.Application) {
			placeInto(app, "", "vela-system")
			deployTogether(app)
		})
	})

	It("still deploys into the installer's namespace after the namespace its template sets", func() {
		const ns = "owned-app-health-staged"
		expectFollowsOwned(ns, []string{"vela-system", ns}, []string{"vela-system", ns}, func(app *v1beta1.Application) {
			placeInto(app, "vela-system", ns)
		})
	})
})
