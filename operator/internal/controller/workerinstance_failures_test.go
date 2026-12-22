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
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"

	computev1alpha1 "spark/api/v1alpha1"
)

var _ = Describe("WorkerInstance API failures", func() {
	var (
		ctx       context.Context
		namespace string
	)

	BeforeEach(func() {
		ctx = context.Background()
		namespace = newTestNamespace(ctx)
		createTemplate(ctx, namespace, "template1", podSpecWithSecretVolumes("secret1"))
	})

	It("fails when the API server rejects a copy, and deletes the copies already created", func() {
		// A TLS Secret needs its certificate and key, which only the API server checks
		incomplete := opaqueSecret("secret2", map[string]string{"k": "sentinel-51c0"})
		incomplete.Type = corev1.SecretTypeTLS
		createInstance(ctx, namespace, "a", "template1", "w1",
			embed(opaqueSecret("secret1", map[string]string{"k": "sentinel-51c0"}), incomplete))
		r, recorder := newTestReconciler(k8sClient)

		_, err := reconcileInstance(ctx, r, namespace, "a")
		Expect(err).ToNot(HaveOccurred())

		instance := getInstance(ctx, namespace, "a")
		Expect(instance.Status.ProvisioningState).To(Equal(computev1alpha1.WorkerProvisioningFailed))
		condition := meta.FindStatusCondition(instance.Status.Conditions, string(computev1alpha1.WorkerProvisioningFailed))
		Expect(condition).ToNot(BeNil())
		Expect(condition.Reason).To(Equal("SecretCreationFailed"))
		Expect(condition.Message + strings.Join(drainEvents(recorder), "")).ToNot(ContainSubstring("sentinel-51c0"))
		Expect(listJobs(ctx, namespace)).To(BeEmpty())
		Expect(listSecrets(ctx, namespace)).To(HaveLen(1))

		deleteInstanceFully(ctx, r, namespace, "a")
		Expect(listSecrets(ctx, namespace)).To(BeEmpty())
	})

	Context("during deletion", func() {
		var r *WorkerInstanceReconciler

		BeforeEach(func() {
			createInstance(ctx, namespace, "a", "template1", "w1", embed(opaqueSecret("secret1", map[string]string{"k": "v"})))
			r, _ = newTestReconciler(k8sClient)
			_, err := reconcileInstance(ctx, r, namespace, "a")
			Expect(err).ToNot(HaveOccurred())
			Expect(k8sClient.Delete(ctx, getInstance(ctx, namespace, "a"))).To(Succeed())
		})

		removeJob := func() {
			_, err := reconcileInstance(ctx, r, namespace, "a")
			Expect(err).ToNot(HaveOccurred())
			simulateJobGarbageCollection(ctx, namespace, expectedJobName("w1"))
		}

		// The copy must survive the failure too: a pod may still use it
		expectRecovery := func(faulty *faultyClient) {
			faulty.Client = k8sClient
			fr, _ := newTestReconciler(faulty)

			_, err := reconcileInstance(ctx, fr, namespace, "a")
			Expect(err).To(MatchError(ContainSubstring("injected failure")))
			Expect(getInstance(ctx, namespace, "a").Finalizers).To(ContainElement(finalizerName))
			Expect(listSecrets(ctx, namespace)).To(HaveLen(1))

			removeJob()
			if instanceExists(ctx, namespace, "a") {
				_, err = reconcileInstance(ctx, fr, namespace, "a")
				Expect(err).ToNot(HaveOccurred())
			}
			Expect(instanceExists(ctx, namespace, "a")).To(BeFalse())
			Expect(listSecrets(ctx, namespace)).To(BeEmpty())
			Expect(listJobs(ctx, namespace)).To(BeEmpty())
		}

		It("keeps the finalizer when the Job cannot be read", func() {
			expectRecovery(&faultyClient{failGetOnce: expectedJobName("w1")})
		})

		It("keeps the finalizer when the Job cannot be deleted", func() {
			expectRecovery(&faultyClient{failDeleteOnce: expectedJobName("w1")})
		})

		It("keeps the finalizer when the Secrets cannot be listed", func() {
			removeJob()
			expectRecovery(&faultyClient{failSecretListOnce: true})
		})

		It("keeps the finalizer when a copy known only from the mappings cannot be read", func() {
			removeJob()

			copyName := expectedCopyName("w1", "secret1")
			secret, err := getSecret(ctx, namespace, copyName)
			Expect(err).ToNot(HaveOccurred())
			secret.Labels = nil
			Expect(k8sClient.Update(ctx, secret)).To(Succeed())

			expectRecovery(&faultyClient{failGetOnce: copyName})
		})
	})
})
