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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1alpha1 "spark/api/v1alpha1"
)

// envtest runs no quota controller, so the status that the API server enforces is written here
func setQuota(ctx context.Context, namespace string, item corev1.ResourceName, limit string) {
	hard := corev1.ResourceList{item: resource.MustParse(limit)}
	quota := &corev1.ResourceQuota{}

	err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: "quota"}, quota)
	if errors.IsNotFound(err) {
		quota = &corev1.ResourceQuota{
			ObjectMeta: metav1.ObjectMeta{Name: "quota", Namespace: namespace},
			Spec:       corev1.ResourceQuotaSpec{Hard: hard},
		}
		Expect(k8sClient.Create(ctx, quota)).To(Succeed())
		quota.Status.Used = corev1.ResourceList{item: resource.MustParse("0")}
	} else {
		Expect(err).ToNot(HaveOccurred())
		quota.Spec.Hard = hard
		used := quota.Status.Used
		Expect(k8sClient.Update(ctx, quota)).To(Succeed())
		quota.Status.Used = used
	}

	quota.Status.Hard = hard
	Expect(k8sClient.Status().Update(ctx, quota)).To(Succeed())
}

type forbiddenJobClient struct {
	client.Client
}

func (c *forbiddenJobClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if _, ok := obj.(*corev1.Secret); ok {
		return c.Client.Create(ctx, obj, opts...)
	}
	return errors.NewForbidden(schema.GroupResource{Group: "batch", Resource: "jobs"}, obj.GetName(), nil)
}

var _ = Describe("WorkerInstance under a namespace quota", func() {
	const (
		jobs    = corev1.ResourceName("count/jobs.batch")
		secrets = corev1.ResourceName("count/secrets")
	)

	var (
		ctx       context.Context
		namespace string
	)

	BeforeEach(func() {
		ctx = context.Background()
		namespace = newTestNamespace(ctx)
		createTemplate(ctx, namespace, "template1", podSpecWithSecretVolumes("secret1", "secret2"))
		createInstance(ctx, namespace, "a", "template1", "w1",
			embed(opaqueSecret("secret1", map[string]string{"k": "v1"}), opaqueSecret("secret2", map[string]string{"k": "v2"})))
	})

	expectWaiting := func(r *WorkerInstanceReconciler) {
		result, err := reconcileInstance(ctx, r, namespace, "a")
		Expect(err).ToNot(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(quotaRequeueInterval))

		instance := getInstance(ctx, namespace, "a")
		Expect(instance.Status.ProvisioningState).To(Equal(computev1alpha1.WorkerProvisioningCreating))
		condition := meta.FindStatusCondition(instance.Status.Conditions, quotaExceededConditionType)
		Expect(condition).ToNot(BeNil())
		Expect(condition.Status).To(Equal(metav1.ConditionTrue))
		Expect(condition.Message).To(ContainSubstring("exceeded quota: quota"))
	}

	expectRunning := func(r *WorkerInstanceReconciler) {
		_, err := reconcileInstance(ctx, r, namespace, "a")
		Expect(err).ToNot(HaveOccurred())

		instance := getInstance(ctx, namespace, "a")
		Expect(instance.Status.ProvisioningState).To(Equal(computev1alpha1.WorkerProvisioningRunning))
		Expect(meta.IsStatusConditionFalse(instance.Status.Conditions, quotaExceededConditionType)).To(BeTrue())
		Expect(instance.Status.SecretMappings).To(HaveLen(2))
		Expect(listSecrets(ctx, namespace)).To(HaveLen(2))
		Expect(listJobs(ctx, namespace)).To(HaveLen(1))
	}

	It("waits for a Job quota, warns once and runs when quota frees up", func() {
		setQuota(ctx, namespace, jobs, "0")
		r, recorder := newTestReconciler(k8sClient)

		expectWaiting(r)
		Expect(drainEvents(recorder)).To(ConsistOf(HavePrefix("Warning QuotaExceeded")))

		expectWaiting(r)
		Expect(drainEvents(recorder)).To(BeEmpty())

		setQuota(ctx, namespace, jobs, "1")
		expectRunning(r)
	})

	It("keeps the copies that fit a Secret quota and creates the rest later", func() {
		setQuota(ctx, namespace, secrets, "1")
		r, _ := newTestReconciler(k8sClient)

		expectWaiting(r)
		Expect(listSecrets(ctx, namespace)).To(HaveLen(1))
		Expect(listJobs(ctx, namespace)).To(BeEmpty())

		setQuota(ctx, namespace, secrets, "2")
		expectRunning(r)
	})

	It("replaces only the copies whose Secret was edited during the wait", func() {
		setQuota(ctx, namespace, jobs, "0")
		r, _ := newTestReconciler(k8sClient)
		expectWaiting(r)

		unchanged, err := getSecret(ctx, namespace, expectedCopyName("w1", "secret2"))
		Expect(err).ToNot(HaveOccurred())

		instance := getInstance(ctx, namespace, "a")
		instance.Spec.Secrets = embed(
			corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "secret1"}, StringData: map[string]string{"k": "edited"}},
			opaqueSecret("secret2", map[string]string{"k": "v2"}))
		Expect(k8sClient.Update(ctx, instance)).To(Succeed())
		expectWaiting(r)

		replaced, err := getSecret(ctx, namespace, expectedCopyName("w1", "secret1"))
		Expect(err).ToNot(HaveOccurred())
		Expect(replaced.Data).To(HaveKeyWithValue("k", []byte("edited")))

		// Edited stringData must compare equal to the stored data, or every retry would replace the copy
		setQuota(ctx, namespace, jobs, "1")
		expectRunning(r)
		for name, uid := range map[string]types.UID{"secret1": replaced.UID, "secret2": unchanged.UID} {
			secret, err := getSecret(ctx, namespace, expectedCopyName("w1", name))
			Expect(err).ToNot(HaveOccurred())
			Expect(secret.UID).To(Equal(uid))
		}
	})

	It("deletes a waiting instance and its copies", func() {
		setQuota(ctx, namespace, secrets, "1")
		r, _ := newTestReconciler(k8sClient)
		expectWaiting(r)

		deleteInstanceFully(ctx, r, namespace, "a")
		Expect(listSecrets(ctx, namespace)).To(BeEmpty())
	})

	It("stops reporting the quota when another instance takes the copy name", func() {
		setQuota(ctx, namespace, secrets, "0")
		r, _ := newTestReconciler(k8sClient)
		expectWaiting(r)

		setQuota(ctx, namespace, secrets, "1")
		Expect(k8sClient.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name:        expectedCopyName("w1", "secret1"),
			Namespace:   namespace,
			Annotations: map[string]string{associatedToAnnotationName: "b"},
		}})).To(Succeed())

		_, err := reconcileInstance(ctx, r, namespace, "a")
		Expect(err).ToNot(HaveOccurred())

		conditions := getInstance(ctx, namespace, "a").Status.Conditions
		Expect(meta.IsStatusConditionTrue(conditions, blockedConditionType)).To(BeTrue())
		Expect(meta.IsStatusConditionFalse(conditions, quotaExceededConditionType)).To(BeTrue())
	})

	It("still fails permanently on another Forbidden error", func() {
		r, _ := newTestReconciler(&forbiddenJobClient{Client: k8sClient})

		_, err := reconcileInstance(ctx, r, namespace, "a")
		Expect(err).ToNot(HaveOccurred())
		Expect(getInstance(ctx, namespace, "a").Status.ProvisioningState).To(Equal(computev1alpha1.WorkerProvisioningFailed))
	})
})
