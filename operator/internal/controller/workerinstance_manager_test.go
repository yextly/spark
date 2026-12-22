/*
Copyright 2026.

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

package controller

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	computev1alpha1 "spark/api/v1alpha1"
)

var _ = Describe("WorkerInstance controller in a running manager", func() {
	const timeout = 30 * time.Second

	It("runs an instance and removes it with its copies when its Job disappears", func() {
		ctx := context.Background()
		namespace := newTestNamespace(ctx)

		// Limited to one namespace, so the objects left by the other specs are not reconciled
		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme:  scheme.Scheme,
			Metrics: metricsserver.Options{BindAddress: "0"},
			Cache:   cache.Options{DefaultNamespaces: map[string]cache.Config{namespace: {}}},
		})
		Expect(err).ToNot(HaveOccurred())
		Expect((&WorkerInstanceReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme()}).SetupWithManager(mgr)).To(Succeed())

		mgrCtx, stop := context.WithCancel(ctx)
		stopped := make(chan error, 1)
		go func() { stopped <- mgr.Start(mgrCtx) }()
		DeferCleanup(func() {
			stop()
			Eventually(stopped, timeout).Should(Receive(BeNil()))
		})

		createTemplate(ctx, namespace, "template1", podSpecWithSecretVolumes("secret1"))
		createInstance(ctx, namespace, "a", "template1", "w1", embed(opaqueSecret("secret1", map[string]string{"k": "v"})))

		Eventually(func() computev1alpha1.WorkerProvisioningState {
			return getInstance(ctx, namespace, "a").Status.ProvisioningState
		}, timeout).Should(Equal(computev1alpha1.WorkerProvisioningRunning))
		Expect(listSecrets(ctx, namespace)).To(HaveLen(1))

		// From here on only the Job watch can wake the controller up
		job, err := getJob(ctx, namespace, expectedJobName("w1"))
		Expect(err).ToNot(HaveOccurred())
		Expect(k8sClient.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground))).To(Succeed())

		Eventually(func() bool { return instanceExists(ctx, namespace, "a") }, timeout).Should(BeFalse())
		Expect(listSecrets(ctx, namespace)).To(BeEmpty())
	})

	It("maps a Job to its instance and ignores Jobs without the annotation", func() {
		owned := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
			Name:        "job1",
			Namespace:   "ns1",
			Annotations: map[string]string{associatedToAnnotationName: "a"},
		}}

		Expect(requestsForJob(context.Background(), owned)).To(Equal([]reconcile.Request{
			{NamespacedName: types.NamespacedName{Namespace: "ns1", Name: "a"}},
		}))
		Expect(requestsForJob(context.Background(), &batchv1.Job{})).To(BeEmpty())
	})
})
