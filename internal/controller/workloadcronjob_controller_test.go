package controller

import (
	"context"
	"strings"
	"testing"

	workloadsv1alpha1 "github.com/opensoha/soha-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func TestReconcileSupportsAllSourceKinds(t *testing.T) {
	tests := []struct {
		kind   workloadsv1alpha1.WorkloadKind
		source client.Object
	}{
		{kind: workloadsv1alpha1.WorkloadKindDeployment, source: testDeployment("source:v2")},
		{kind: workloadsv1alpha1.WorkloadKindStatefulSet, source: testStatefulSet("source:v2")},
		{kind: workloadsv1alpha1.WorkloadKindDaemonSet, source: testDaemonSet("source:v2")},
	}
	for _, tt := range tests {
		t.Run(string(tt.kind), func(t *testing.T) {
			resource := testWorkloadCronJob(tt.kind)
			reconciler := newTestReconciler(t, resource, tt.source)
			reconcileOnce(t, reconciler)

			var target batchv1.CronJob
			mustGet(t, reconciler.Client, types.NamespacedName{Namespace: "default", Name: "nightly"}, &target)
			if got := target.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Image; got != "source:v2" {
				t.Fatalf("target image = %q, want source:v2", got)
			}
			if !metav1.IsControlledBy(&target, resource) {
				t.Fatal("CronJob is not controlled by WorkloadCronJob")
			}

			var current workloadsv1alpha1.WorkloadCronJob
			mustGet(t, reconciler.Client, client.ObjectKeyFromObject(resource), &current)
			ready := meta.FindStatusCondition(current.Status.Conditions, conditionReady)
			if ready == nil || ready.Status != metav1.ConditionTrue || ready.Reason != "Reconciled" {
				t.Fatalf("Ready condition = %#v", ready)
			}
			if current.Status.SourceImage != "source:v2" || current.Status.CronJobRef == nil {
				t.Fatalf("status = %#v", current.Status)
			}
			if current.Status.CronJobRef.ResourceVersion == "" || current.Status.CronJobRef.ResourceVersion != target.ResourceVersion {
				t.Fatal("status must identify the observed CronJob version")
			}
		})
	}
}

func TestDeletingWorkloadCronJobSuspendsWithoutRecreatingOrRemovingFinalizers(t *testing.T) {
	for _, exists := range []bool{false, true} {
		t.Run(map[bool]string{false: "no target", true: "existing target"}[exists], func(t *testing.T) {
			resource := testWorkloadCronJob(workloadsv1alpha1.WorkloadKindDeployment)
			resource.Finalizers = []string{"example.com/hold"}
			reconciler := newTestReconciler(t, resource, testDeployment("source:v1"))
			if exists {
				reconcileOnce(t, reconciler)
			}
			mustGet(t, reconciler.Client, client.ObjectKeyFromObject(resource), resource)
			if err := reconciler.Delete(context.Background(), resource); err != nil {
				t.Fatal(err)
			}
			reconcileOnce(t, reconciler)
			mustGet(t, reconciler.Client, client.ObjectKeyFromObject(resource), resource)
			if resource.DeletionTimestamp == nil || len(resource.Finalizers) != 1 {
				t.Fatal("deletion boundary was lost")
			}
			var target batchv1.CronJob
			err := reconciler.Get(context.Background(), client.ObjectKeyFromObject(resource), &target)
			if !exists {
				if !apierrors.IsNotFound(err) {
					t.Fatalf("deletion created a target: %v", err)
				}
				return
			}
			if err != nil || target.Spec.Suspend == nil || !*target.Spec.Suspend {
				t.Fatalf("deleting resource did not suspend its target: %v", err)
			}
		})
	}
}

func TestReconcileUpdatesImageWhenSourceChanges(t *testing.T) {
	resource := testWorkloadCronJob(workloadsv1alpha1.WorkloadKindDeployment)
	reconciler := newTestReconciler(t, resource, testDeployment("source:v1"))
	reconcileOnce(t, reconciler)

	var source appsv1.Deployment
	mustGet(t, reconciler.Client, types.NamespacedName{Namespace: "default", Name: "api"}, &source)
	source.Spec.Template.Spec.Containers[0].Image = "source:v2"
	if err := reconciler.Update(context.Background(), &source); err != nil {
		t.Fatalf("update source: %v", err)
	}
	reconcileOnce(t, reconciler)

	var target batchv1.CronJob
	mustGet(t, reconciler.Client, types.NamespacedName{Namespace: "default", Name: "nightly"}, &target)
	if got := target.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Image; got != "source:v2" {
		t.Fatalf("target image = %q, want source:v2", got)
	}
}

func TestReconcileUpdatesRuntimeEnvironmentWhenSourceChanges(t *testing.T) {
	resource := testWorkloadCronJob(workloadsv1alpha1.WorkloadKindDeployment)
	podSpec := &resource.Spec.CronJobSpec.JobTemplate.Spec.Template.Spec
	target := &podSpec.Containers[0]
	target.Command = []string{"job-command"}
	target.Args = []string{"job-argument"}
	target.Env = []corev1.EnvVar{{Name: "VERSION", Value: "snapshot"}}
	target.VolumeMounts = []corev1.VolumeMount{{Name: "snapshot", MountPath: "/runtime"}}
	podSpec.Volumes = []corev1.Volume{
		{Name: "snapshot", VolumeSource: configMapVolumeSource("snapshot")},
		{Name: "job-only", VolumeSource: configMapVolumeSource("job-only")},
	}

	source := testDeployment("source:v1")
	setRuntimeEnvironment(&source.Spec.Template, "v1")
	reconciler := newTestReconciler(t, resource, source)
	reconcileOnce(t, reconciler)
	assertRuntimeEnvironment(t, reconciler.Client, "v1")

	var currentSource appsv1.Deployment
	mustGet(t, reconciler.Client, types.NamespacedName{Namespace: "default", Name: "api"}, &currentSource)
	setRuntimeEnvironment(&currentSource.Spec.Template, "v2")
	if err := reconciler.Update(context.Background(), &currentSource); err != nil {
		t.Fatalf("update source: %v", err)
	}
	reconcileOnce(t, reconciler)
	assertRuntimeEnvironment(t, reconciler.Client, "v2")

	mustGet(t, reconciler.Client, types.NamespacedName{Namespace: "default", Name: "api"}, &currentSource)
	currentSource.Spec.Template.Spec.Containers[0].Image = "source:v3"
	currentSource.Spec.Template.Spec.Containers[0].Env = nil
	currentSource.Spec.Template.Spec.Containers[0].EnvFrom = nil
	currentSource.Spec.Template.Spec.Containers[0].VolumeMounts = nil
	currentSource.Spec.Template.Spec.Volumes = nil
	if err := reconciler.Update(context.Background(), &currentSource); err != nil {
		t.Fatalf("clear source runtime: %v", err)
	}
	reconcileOnce(t, reconciler)
	assertRuntimeEnvironmentCleared(t, reconciler.Client)
}

func TestReconcilePreservesCronJobSchedulingGroup(t *testing.T) {
	resource := testWorkloadCronJob(workloadsv1alpha1.WorkloadKindDeployment)
	source := testDeployment("source:v1")
	sourceGroupName, cronJobGroupName := "source-group", "cronjob-group"
	source.Spec.Template.Spec.SchedulingGroup = &corev1.PodSchedulingGroup{PodGroupName: &sourceGroupName}
	group := &corev1.PodSchedulingGroup{PodGroupName: &cronJobGroupName}
	resource.Spec.CronJobSpec.JobTemplate.Spec.Template.Spec.SchedulingGroup = group
	reconciler := newTestReconciler(t, resource, source)
	reconcileOnce(t, reconciler)

	var target batchv1.CronJob
	mustGet(t, reconciler.Client, types.NamespacedName{Namespace: "default", Name: "nightly"}, &target)
	if !equality.Semantic.DeepEqual(target.Spec.JobTemplate.Spec.Template.Spec.SchedulingGroup, group) {
		t.Fatal("CronJob scheduling group did not retain its declared snapshot")
	}
	if target.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Image != "source:v1" {
		t.Fatal("target image did not follow sourceRef")
	}
}

func TestReconcileRejectsMissingSourceVolume(t *testing.T) {
	resource := testWorkloadCronJob(workloadsv1alpha1.WorkloadKindDeployment)
	source := testDeployment("source:v1")
	source.Spec.Template.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "missing", MountPath: "/runtime"}}
	reconciler := newTestReconciler(t, resource, source)
	reconcileOnce(t, reconciler)

	var target batchv1.CronJob
	if err := reconciler.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "nightly"}, &target); !apierrors.IsNotFound(err) {
		t.Fatalf("target error = %v, want not found", err)
	}
	var current workloadsv1alpha1.WorkloadCronJob
	mustGet(t, reconciler.Client, client.ObjectKeyFromObject(resource), &current)
	ready := meta.FindStatusCondition(current.Status.Conditions, conditionReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != "SourceVolumeNotFound" {
		t.Fatalf("Ready condition = %#v", ready)
	}
}

func TestReconcileRejectsSourceVolumeConflictWithSidecar(t *testing.T) {
	resource := testWorkloadCronJob(workloadsv1alpha1.WorkloadKindDeployment)
	podSpec := &resource.Spec.CronJobSpec.JobTemplate.Spec.Template.Spec
	podSpec.Containers = append(podSpec.Containers, corev1.Container{
		Name: "sidecar", Image: "sidecar:v1", VolumeMounts: []corev1.VolumeMount{{Name: "shared", MountPath: "/shared"}},
	})
	podSpec.Volumes = []corev1.Volume{{Name: "shared", VolumeSource: configMapVolumeSource("job-sidecar")}}
	source := testDeployment("source:v1")
	source.Spec.Template.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "shared", MountPath: "/runtime"}}
	source.Spec.Template.Spec.Volumes = []corev1.Volume{{Name: "shared", VolumeSource: configMapVolumeSource("source-runtime")}}
	reconciler := newTestReconciler(t, resource, source)
	reconcileOnce(t, reconciler)

	var target batchv1.CronJob
	if err := reconciler.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "nightly"}, &target); !apierrors.IsNotFound(err) {
		t.Fatalf("target error = %v, want not found", err)
	}
	var current workloadsv1alpha1.WorkloadCronJob
	mustGet(t, reconciler.Client, client.ObjectKeyFromObject(resource), &current)
	ready := meta.FindStatusCondition(current.Status.Conditions, conditionReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != "InvalidSpec" {
		t.Fatalf("Ready condition = %#v", ready)
	}
}

func TestReconcileSuspendsTargetWhenSourceDisappears(t *testing.T) {
	resource := testWorkloadCronJob(workloadsv1alpha1.WorkloadKindDeployment)
	source := testDeployment("source:v1")
	reconciler := newTestReconciler(t, resource, source)
	reconcileOnce(t, reconciler)
	if err := reconciler.Delete(context.Background(), source); err != nil {
		t.Fatalf("delete source: %v", err)
	}
	reconcileOnce(t, reconciler)

	var target batchv1.CronJob
	mustGet(t, reconciler.Client, types.NamespacedName{Namespace: "default", Name: "nightly"}, &target)
	if target.Spec.Suspend == nil || !*target.Spec.Suspend {
		t.Fatal("CronJob was not suspended after the source disappeared")
	}
	var current workloadsv1alpha1.WorkloadCronJob
	mustGet(t, reconciler.Client, client.ObjectKeyFromObject(resource), &current)
	ready := meta.FindStatusCondition(current.Status.Conditions, conditionReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != "SourceNotFound" {
		t.Fatalf("Ready condition = %#v", ready)
	}
}

func TestReconcileSafelyPausesWhenSourceIsDeleting(t *testing.T) {
	sources := []struct {
		kind   workloadsv1alpha1.WorkloadKind
		source client.Object
	}{
		{workloadsv1alpha1.WorkloadKindDeployment, testDeployment("source:v1")},
		{workloadsv1alpha1.WorkloadKindStatefulSet, testStatefulSet("source:v1")},
		{workloadsv1alpha1.WorkloadKindDaemonSet, testDaemonSet("source:v1")},
	}
	for _, tt := range sources {
		for _, exists := range []bool{false, true} {
			t.Run(string(tt.kind)+map[bool]string{false: "/no-target", true: "/existing-target"}[exists], func(t *testing.T) {
				source := tt.source.DeepCopyObject().(client.Object)
				source.SetFinalizers([]string{"example.com/hold"})
				resource := testWorkloadCronJob(tt.kind)
				reconciler := newTestReconciler(t, resource, source)
				if exists {
					reconcileOnce(t, reconciler)
				}
				if err := reconciler.Delete(context.Background(), source); err != nil {
					t.Fatalf("delete source: %v", err)
				}
				for range 2 {
					reconcileOnce(t, reconciler)
				}
				mustGet(t, reconciler.Client, client.ObjectKeyFromObject(source), source)
				if source.GetDeletionTimestamp() == nil || len(source.GetFinalizers()) != 1 {
					t.Fatal("source deletion boundary was lost")
				}
				var target batchv1.CronJob
				err := reconciler.Get(context.Background(), client.ObjectKeyFromObject(resource), &target)
				if !exists {
					if !apierrors.IsNotFound(err) {
						t.Fatalf("deleting source created a target: %v", err)
					}
				} else if err != nil || target.Spec.Suspend == nil || !*target.Spec.Suspend {
					t.Fatalf("deleting source did not suspend its target: %v", err)
				}
				mustGet(t, reconciler.Client, client.ObjectKeyFromObject(resource), resource)
				ready := meta.FindStatusCondition(resource.Status.Conditions, conditionReady)
				if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != "SourceDeleting" {
					t.Fatalf("Ready condition = %#v", ready)
				}
			})
		}
	}
}

func TestReconcileDoesNotAdoptForeignCronJob(t *testing.T) {
	resource := testWorkloadCronJob(workloadsv1alpha1.WorkloadKindDeployment)
	foreign := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "default"},
		Spec: batchv1.CronJobSpec{
			Schedule: "0 0 * * *",
			JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				Containers:    []corev1.Container{{Name: "task", Image: "foreign:v1"}},
			}}}},
		},
	}
	reconciler := newTestReconciler(t, resource, testDeployment("source:v2"), foreign)
	reconcileOnce(t, reconciler)

	var target batchv1.CronJob
	mustGet(t, reconciler.Client, client.ObjectKeyFromObject(foreign), &target)
	if got := target.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Image; got != "foreign:v1" {
		t.Fatalf("foreign target image changed to %q", got)
	}
	var current workloadsv1alpha1.WorkloadCronJob
	mustGet(t, reconciler.Client, client.ObjectKeyFromObject(resource), &current)
	ready := meta.FindStatusCondition(current.Status.Conditions, conditionReady)
	if ready == nil || ready.Reason != "TargetConflict" {
		t.Fatalf("Ready condition = %#v", ready)
	}
}

func TestTargetDeleteRequestRecoversFromForeignCronJobConflict(t *testing.T) {
	resource := testWorkloadCronJob(workloadsv1alpha1.WorkloadKindDeployment)
	foreign := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "default"},
		Spec: batchv1.CronJobSpec{
			Schedule: "0 0 * * *",
			JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				Containers:    []corev1.Container{{Name: "task", Image: "foreign:v1"}},
			}}}},
		},
	}
	reconciler := newTestReconciler(t, resource, testDeployment("source:v2"), foreign)
	reconcileOnce(t, reconciler)

	var current workloadsv1alpha1.WorkloadCronJob
	mustGet(t, reconciler.Client, client.ObjectKeyFromObject(resource), &current)
	ready := meta.FindStatusCondition(current.Status.Conditions, conditionReady)
	if ready == nil || ready.Reason != "TargetConflict" {
		t.Fatalf("Ready condition = %#v", ready)
	}

	if err := reconciler.Delete(context.Background(), foreign); err != nil {
		t.Fatalf("delete foreign target: %v", err)
	}
	requests := reconciler.requestsForTarget(context.Background(), foreign)
	if len(requests) != 1 || requests[0].NamespacedName != client.ObjectKeyFromObject(foreign) {
		t.Fatalf("target requests = %#v", requests)
	}
	if _, err := reconciler.Reconcile(context.Background(), requests[0]); err != nil {
		t.Fatalf("reconcile target delete: %v", err)
	}

	var target batchv1.CronJob
	mustGet(t, reconciler.Client, client.ObjectKeyFromObject(foreign), &target)
	if got := target.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Image; got != "source:v2" {
		t.Fatalf("target image = %q, want source:v2", got)
	}
	if !metav1.IsControlledBy(&target, resource) {
		t.Fatal("replacement CronJob is not controlled by WorkloadCronJob")
	}
}

func TestSourceRequestsUseIndexedReference(t *testing.T) {
	matching := testWorkloadCronJob(workloadsv1alpha1.WorkloadKindDeployment)
	unrelated := testWorkloadCronJob(workloadsv1alpha1.WorkloadKindDeployment)
	unrelated.Name = "other"
	unrelated.Spec.SourceRef.Name = "other-source"
	reconciler := newTestReconciler(t, matching, unrelated)

	requests := reconciler.requestsForSource(context.Background(), testDeployment("source:v1"))
	if len(requests) != 1 || requests[0].NamespacedName != client.ObjectKeyFromObject(matching) {
		t.Fatalf("source requests = %#v", requests)
	}
	if requests := reconciler.requestsForSource(context.Background(), &corev1.ConfigMap{}); requests != nil {
		t.Fatalf("unsupported source requests = %#v, want nil", requests)
	}
}

func TestTargetRequestsRequireNamespacedName(t *testing.T) {
	reconciler := &WorkloadCronJobReconciler{}
	if requests := reconciler.requestsForTarget(context.Background(), &batchv1.CronJob{}); requests != nil {
		t.Fatalf("target requests = %#v, want nil", requests)
	}
}

func newTestReconciler(t *testing.T, objects ...client.Object) *WorkloadCronJobReconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("add Kubernetes scheme: %v", err)
	}
	if err := workloadsv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add WorkloadCronJob scheme: %v", err)
	}
	return &WorkloadCronJobReconciler{
		Client: fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&workloadsv1alpha1.WorkloadCronJob{}).
			WithIndex(&workloadsv1alpha1.WorkloadCronJob{}, sourceReferenceIndex, func(object client.Object) []string {
				resource := object.(*workloadsv1alpha1.WorkloadCronJob)
				return []string{sourceReferenceKey(resource.Namespace, resource.Spec.SourceRef)}
			}).
			WithObjects(objects...).
			Build(),
		Scheme: scheme,
	}
}

func reconcileOnce(t *testing.T, reconciler *WorkloadCronJobReconciler) {
	t.Helper()
	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "nightly"}})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
}

func mustGet(t *testing.T, client client.Client, key types.NamespacedName, object client.Object) {
	t.Helper()
	if err := client.Get(context.Background(), key, object); err != nil {
		t.Fatalf("get %T %s: %v", object, key, err)
	}
}

func testWorkloadCronJob(kind workloadsv1alpha1.WorkloadKind) *workloadsv1alpha1.WorkloadCronJob {
	return &workloadsv1alpha1.WorkloadCronJob{
		TypeMeta: metav1.TypeMeta{APIVersion: workloadsv1alpha1.GroupVersion.String(), Kind: "WorkloadCronJob"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "nightly", Namespace: "default", UID: types.UID("workload-cronjob-uid"), Generation: 1,
		},
		Spec: workloadsv1alpha1.WorkloadCronJobSpec{
			SourceRef:       workloadsv1alpha1.WorkloadReference{Kind: kind, Name: "api", Container: "app"},
			TargetContainer: "task",
			CronJobSpec: batchv1.CronJobSpec{
				Schedule: "*/5 * * * *",
				JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers:    []corev1.Container{{Name: "task", Image: "snapshot:v1"}},
				}}}},
			},
		},
	}
}

func testDeployment(image string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "default", UID: types.UID("source-uid")},
		Spec:       appsv1.DeploymentSpec{Template: testPodTemplate(image)},
	}
}

func testStatefulSet(image string) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "default", UID: types.UID("source-uid")},
		Spec:       appsv1.StatefulSetSpec{Template: testPodTemplate(image)},
	}
}

func testDaemonSet(image string) *appsv1.DaemonSet {
	return &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "default", UID: types.UID("source-uid")},
		Spec:       appsv1.DaemonSetSpec{Template: testPodTemplate(image)},
	}
}

func testPodTemplate(image string) corev1.PodTemplateSpec {
	return corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: image}}}}
}

func setRuntimeEnvironment(template *corev1.PodTemplateSpec, version string) {
	configMapName := "runtime-" + version
	container := &template.Spec.Containers[0]
	container.Image = "source:" + version
	container.Env = []corev1.EnvVar{{Name: "VERSION", Value: version}}
	container.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: configMapName}}}}
	container.VolumeMounts = []corev1.VolumeMount{{Name: configMapName, MountPath: "/runtime", ReadOnly: true}}
	template.Spec.Volumes = []corev1.Volume{{Name: configMapName, VolumeSource: configMapVolumeSource(configMapName)}}
}

func configMapVolumeSource(name string) corev1.VolumeSource {
	return corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: name}}}
}

func assertRuntimeEnvironment(t *testing.T, client client.Client, version string) {
	t.Helper()
	var target batchv1.CronJob
	mustGet(t, client, types.NamespacedName{Namespace: "default", Name: "nightly"}, &target)
	container := target.Spec.JobTemplate.Spec.Template.Spec.Containers[0]
	configMapName := "runtime-" + version
	if container.Image != "source:"+version || !equality.Semantic.DeepEqual(container.Env, []corev1.EnvVar{{Name: "VERSION", Value: version}}) {
		t.Fatalf("target runtime = %#v", container)
	}
	if len(container.EnvFrom) != 1 || container.EnvFrom[0].ConfigMapRef == nil || container.EnvFrom[0].ConfigMapRef.Name != configMapName {
		t.Fatalf("target envFrom = %#v", container.EnvFrom)
	}
	if !equality.Semantic.DeepEqual(container.VolumeMounts, []corev1.VolumeMount{{Name: configMapName, MountPath: "/runtime", ReadOnly: true}}) {
		t.Fatalf("target volumeMounts = %#v", container.VolumeMounts)
	}
	if !equality.Semantic.DeepEqual(container.Command, []string{"job-command"}) || !equality.Semantic.DeepEqual(container.Args, []string{"job-argument"}) {
		t.Fatalf("job command changed: command=%v args=%v", container.Command, container.Args)
	}
	volumes := target.Spec.JobTemplate.Spec.Template.Spec.Volumes
	if len(volumes) != 2 || volumes[0].Name != "job-only" || volumes[1].Name != configMapName || volumes[1].ConfigMap == nil || volumes[1].ConfigMap.Name != configMapName {
		t.Fatalf("target volumes = %#v", volumes)
	}
}

func assertRuntimeEnvironmentCleared(t *testing.T, client client.Client) {
	t.Helper()
	var target batchv1.CronJob
	mustGet(t, client, types.NamespacedName{Namespace: "default", Name: "nightly"}, &target)
	container := target.Spec.JobTemplate.Spec.Template.Spec.Containers[0]
	if container.Image != "source:v3" || len(container.Env) != 0 || len(container.EnvFrom) != 0 || len(container.VolumeMounts) != 0 {
		t.Fatalf("target runtime was not cleared: %#v", container)
	}
	if !equality.Semantic.DeepEqual(container.Command, []string{"job-command"}) || !equality.Semantic.DeepEqual(container.Args, []string{"job-argument"}) {
		t.Fatalf("job command changed: command=%v args=%v", container.Command, container.Args)
	}
	volumes := target.Spec.JobTemplate.Spec.Template.Spec.Volumes
	if len(volumes) != 1 || volumes[0].Name != "job-only" {
		t.Fatalf("target volumes = %#v", volumes)
	}
}

type faultInjectingClient struct {
	client.Client
	getErr    func(key client.ObjectKey, obj client.Object) error
	updateErr func(obj client.Object, opts ...client.UpdateOption) error
}

func (f *faultInjectingClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if f.getErr != nil {
		if err := f.getErr(key, obj); err != nil {
			return err
		}
	}
	return f.Client.Get(ctx, key, obj, opts...)
}

func (f *faultInjectingClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if f.updateErr != nil {
		if err := f.updateErr(obj, opts...); err != nil {
			return err
		}
	}
	return f.Client.Update(ctx, obj, opts...)
}

func TestReconcilePermanentCronJobValidationSuspendsWithoutRetry(t *testing.T) {
	resource := testWorkloadCronJob(workloadsv1alpha1.WorkloadKindDeployment)
	reconciler := newTestReconciler(t, resource, testDeployment("source:v1"))
	reconcileOnce(t, reconciler)

	var source appsv1.Deployment
	mustGet(t, reconciler.Client, types.NamespacedName{Namespace: "default", Name: "api"}, &source)
	source.Spec.Template.Spec.Containers[0].Image = "source:v2"
	if err := reconciler.Update(context.Background(), &source); err != nil {
		t.Fatal(err)
	}

	reconciler.Client = &faultInjectingClient{
		Client: reconciler.Client,
		updateErr: func(obj client.Object, opts ...client.UpdateOption) error {
			cj, ok := obj.(*batchv1.CronJob)
			if !ok {
				return nil
			}
			// Allow suspend update; fail dry-run validation as permanent 422 Invalid.
			if cj.Spec.Suspend != nil && *cj.Spec.Suspend {
				return nil
			}
			return apierrors.NewInvalid(schema.GroupKind{Group: "batch", Kind: "CronJob"}, cj.Name, nil)
		},
	}

	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(resource)})
	if err != nil {
		t.Fatalf("expected permanent 422 Invalid to stop retrying, got %v", err)
	}
	var target batchv1.CronJob
	mustGet(t, reconciler.Client, types.NamespacedName{Namespace: "default", Name: "nightly"}, &target)
	if target.Spec.Suspend == nil || !*target.Spec.Suspend {
		t.Fatal("expected existing CronJob to be suspended on permanent InvalidSpec")
	}
	var current workloadsv1alpha1.WorkloadCronJob
	mustGet(t, reconciler.Client, client.ObjectKeyFromObject(resource), &current)
	ready := meta.FindStatusCondition(current.Status.Conditions, conditionReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != "InvalidSpec" {
		t.Fatalf("Ready condition = %#v", ready)
	}
}

func TestReconcileTransientErrorsPreserveHealthyCronJobAndStatus(t *testing.T) {
	resource := testWorkloadCronJob(workloadsv1alpha1.WorkloadKindDeployment)
	reconciler := newTestReconciler(t, resource, testDeployment("source:v1"))
	reconcileOnce(t, reconciler)

	// 1. Transient 503 on observeSource must NOT suspend the healthy CronJob.
	srcErrReconciler := &WorkloadCronJobReconciler{
		Scheme: reconciler.Scheme,
		Client: &faultInjectingClient{
			Client: reconciler.Client,
			getErr: func(_ client.ObjectKey, obj client.Object) error {
				if _, ok := obj.(*appsv1.Deployment); ok {
					return apierrors.NewServiceUnavailable("apiserver restarting")
				}
				return nil
			},
		},
	}
	if _, err := srcErrReconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(resource)}); !apierrors.IsServiceUnavailable(err) {
		t.Fatalf("expected 503 error to retry, got %v", err)
	}
	var target batchv1.CronJob
	mustGet(t, reconciler.Client, types.NamespacedName{Namespace: "default", Name: "nightly"}, &target)
	if target.Spec.Suspend != nil && *target.Spec.Suspend {
		t.Fatal("transient source read error must not suspend healthy CronJob")
	}

	// 2. Transient 409 Conflict on ensureCronJob must NOT clobber Ready or CronJobRef.
	var source appsv1.Deployment
	mustGet(t, reconciler.Client, types.NamespacedName{Namespace: "default", Name: "api"}, &source)
	source.Spec.Template.Spec.Containers[0].Image = "source:v2"
	if err := reconciler.Update(context.Background(), &source); err != nil {
		t.Fatal(err)
	}
	conflictReconciler := &WorkloadCronJobReconciler{
		Scheme: reconciler.Scheme,
		Client: &faultInjectingClient{
			Client: reconciler.Client,
			updateErr: func(obj client.Object, _ ...client.UpdateOption) error {
				if cj, ok := obj.(*batchv1.CronJob); ok {
					return apierrors.NewConflict(schema.GroupResource{Group: "batch", Resource: "cronjobs"}, cj.Name, nil)
				}
				return nil
			},
		},
	}
	if _, err := conflictReconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(resource)}); !apierrors.IsConflict(err) {
		t.Fatalf("expected 409 Conflict error to retry, got %v", err)
	}
	var current workloadsv1alpha1.WorkloadCronJob
	mustGet(t, reconciler.Client, client.ObjectKeyFromObject(resource), &current)
	ready := meta.FindStatusCondition(current.Status.Conditions, conditionReady)
	if ready == nil || ready.Status != metav1.ConditionTrue || current.Status.CronJobRef == nil {
		t.Fatalf("transient 409 clobbered status: %#v", current.Status)
	}
}

func TestForegroundDeletionWithDeletingTargetReturnsCleanly(t *testing.T) {
	resource := testWorkloadCronJob(workloadsv1alpha1.WorkloadKindDeployment)
	resource.Finalizers = []string{"foregroundDeletion"}
	reconciler := newTestReconciler(t, resource, testDeployment("source:v1"))
	reconcileOnce(t, reconciler)

	var target batchv1.CronJob
	mustGet(t, reconciler.Client, types.NamespacedName{Namespace: "default", Name: "nightly"}, &target)
	target.Finalizers = []string{"foregroundDeletion"}
	if err := reconciler.Update(context.Background(), &target); err != nil {
		t.Fatal(err)
	}
	if err := reconciler.Delete(context.Background(), &target); err != nil {
		t.Fatal(err)
	}
	mustGet(t, reconciler.Client, client.ObjectKeyFromObject(resource), resource)
	if err := reconciler.Delete(context.Background(), resource); err != nil {
		t.Fatal(err)
	}
	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(resource)}); err != nil {
		t.Fatalf("expected foreground deletion with deleting target to return nil, got %v", err)
	}
}

func TestReferencedVolumesMissingOrderIsDeterministic(t *testing.T) {
	container := corev1.Container{
		Name: "app",
		VolumeMounts: []corev1.VolumeMount{
			{Name: "data", MountPath: "/data"},
			{Name: "wal", MountPath: "/wal"},
			{Name: "cache", MountPath: "/cache"},
		},
	}
	var first string
	for range 20 {
		_, err := referencedVolumes(nil, container)
		if err == nil {
			t.Fatal("expected missing volume error")
		}
		if first == "" {
			first = err.Error()
		} else if err.Error() != first {
			t.Fatalf("non-deterministic missing volume error: %q vs %q", first, err.Error())
		}
	}
	if !strings.Contains(first, `"data"`) {
		t.Fatalf("expected first declared mount 'data', got %q", first)
	}
}

func TestMergeRuntimeVolumesDefaultModeAndVolumeDevices(t *testing.T) {
	// 1. API-defaulted defaultMode: 420 matches CRD nil defaultMode.
	mode := int32(420)
	resource := testWorkloadCronJob(workloadsv1alpha1.WorkloadKindDeployment)
	podSpec := &resource.Spec.CronJobSpec.JobTemplate.Spec.Template.Spec
	podSpec.Containers = append(podSpec.Containers, corev1.Container{
		Name: "sidecar", Image: "sidecar:v1", VolumeMounts: []corev1.VolumeMount{{Name: "shared", MountPath: "/shared"}},
	})
	podSpec.Volumes = []corev1.Volume{{Name: "shared", VolumeSource: configMapVolumeSource("cfg")}}
	source := testDeployment("source:v1")
	source.Spec.Template.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "shared", MountPath: "/cfg"}}
	source.Spec.Template.Spec.Volumes = []corev1.Volume{{
		Name: "shared",
		VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "cfg"},
				DefaultMode:          &mode,
			},
		},
	}}
	reconciler := newTestReconciler(t, resource, source)
	reconcileOnce(t, reconciler)
	var current workloadsv1alpha1.WorkloadCronJob
	mustGet(t, reconciler.Client, client.ObjectKeyFromObject(resource), &current)
	if ready := meta.FindStatusCondition(current.Status.Conditions, conditionReady); ready == nil || ready.Status != metav1.ConditionTrue {
		t.Fatalf("expected shared volume with defaultMode=420 to succeed, got %#v", ready)
	}

	// 2. Sidecar VolumeDevices conflict must be rejected.
	conflictWCJ := testWorkloadCronJob(workloadsv1alpha1.WorkloadKindDeployment)
	cPod := &conflictWCJ.Spec.CronJobSpec.JobTemplate.Spec.Template.Spec
	cPod.Containers = append(cPod.Containers, corev1.Container{
		Name: "sidecar", Image: "sidecar:v1", VolumeDevices: []corev1.VolumeDevice{{Name: "raw", DevicePath: "/dev/xvda"}},
	})
	cPod.Volumes = []corev1.Volume{{
		Name:         "raw",
		VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "raw-pvc"}},
	}}
	conflictSrc := testDeployment("source:v1")
	conflictSrc.Spec.Template.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "raw", MountPath: "/raw"}}
	conflictSrc.Spec.Template.Spec.Volumes = []corev1.Volume{{Name: "raw", VolumeSource: configMapVolumeSource("raw-cm")}}
	conflictReconciler := newTestReconciler(t, conflictWCJ, conflictSrc)
	reconcileOnce(t, conflictReconciler)
	mustGet(t, conflictReconciler.Client, client.ObjectKeyFromObject(conflictWCJ), &current)
	if ready := meta.FindStatusCondition(current.Status.Conditions, conditionReady); ready == nil || ready.Reason != "InvalidSpec" {
		t.Fatalf("expected VolumeDevices conflict to fail InvalidSpec, got %#v", ready)
	}
}

func TestDesiredCronJobStripsManagedGitOpsMetadata(t *testing.T) {
	resource := testWorkloadCronJob(workloadsv1alpha1.WorkloadKindDeployment)
	resource.Labels = map[string]string{
		"team":                         "platform",
		"argocd.argoproj.io/instance":  "apps",
		"meta.helm.sh/release-name":    "soha",
		"kustomize.toolkit.fluxcd.io/": "prod",
	}
	resource.Annotations = map[string]string{
		"example.com/note":                                 "keep",
		"argocd.argoproj.io/tracking-id":                   "apps:workloads.soha.io/WorkloadCronJob:default/nightly",
		"kubectl.kubernetes.io/last-applied-configuration": "{}",
		"meta.helm.sh/release-namespace":                   "default",
		"helm.toolkit.fluxcd.io/name":                      "soha",
	}
	reconciler := newTestReconciler(t, resource, testDeployment("source:v1"))
	reconcileOnce(t, reconciler)

	var target batchv1.CronJob
	mustGet(t, reconciler.Client, types.NamespacedName{Namespace: "default", Name: "nightly"}, &target)
	if target.Labels["team"] != "platform" || target.Annotations["example.com/note"] != "keep" {
		t.Fatalf("user metadata lost: labels=%v annotations=%v", target.Labels, target.Annotations)
	}
	for _, key := range []string{"argocd.argoproj.io/instance", "meta.helm.sh/release-name", "kustomize.toolkit.fluxcd.io/"} {
		if _, ok := target.Labels[key]; ok {
			t.Fatalf("managed label %q leaked onto CronJob", key)
		}
	}
	for _, key := range []string{"argocd.argoproj.io/tracking-id", "kubectl.kubernetes.io/last-applied-configuration", "meta.helm.sh/release-namespace", "helm.toolkit.fluxcd.io/name"} {
		if _, ok := target.Annotations[key]; ok {
			t.Fatalf("managed annotation %q leaked onto CronJob", key)
		}
	}
}

func TestReconcileRecoversAfterSourceRecreated(t *testing.T) {
	resource := testWorkloadCronJob(workloadsv1alpha1.WorkloadKindDeployment)
	source := testDeployment("source:v1")
	reconciler := newTestReconciler(t, resource, source)
	reconcileOnce(t, reconciler)
	if err := reconciler.Delete(context.Background(), source); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, reconciler)

	recreated := testDeployment("source:v2")
	recreated.UID = types.UID("recreated-source-uid")
	if err := reconciler.Create(context.Background(), recreated); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, reconciler)

	var target batchv1.CronJob
	mustGet(t, reconciler.Client, types.NamespacedName{Namespace: "default", Name: "nightly"}, &target)
	if target.Spec.Suspend != nil && *target.Spec.Suspend {
		t.Fatal("expected CronJob to be unsuspended after source recreation")
	}
	if got := target.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Image; got != "source:v2" {
		t.Fatalf("target image = %q, want source:v2", got)
	}
	var current workloadsv1alpha1.WorkloadCronJob
	mustGet(t, reconciler.Client, client.ObjectKeyFromObject(resource), &current)
	if current.Status.SourceUID != "recreated-source-uid" {
		t.Fatalf("SourceUID = %q, want recreated-source-uid", current.Status.SourceUID)
	}
}

func TestWatchPredicateAndTargetFilterAndMessageTruncation(t *testing.T) {
	pred := workloadCronJobWatchPredicate()
	oldObj := testWorkloadCronJob(workloadsv1alpha1.WorkloadKindDeployment)
	statusOnly := oldObj.DeepCopy()
	statusOnly.ResourceVersion = "2"
	statusOnly.Status.SourceImage = "changed-status-only"
	if pred.Update(event.UpdateEvent{ObjectOld: oldObj, ObjectNew: statusOnly}) {
		t.Fatal("predicate must ignore pure status/resourceVersion updates")
	}
	genChanged := oldObj.DeepCopy()
	genChanged.Generation = 2
	if !pred.Update(event.UpdateEvent{ObjectOld: oldObj, ObjectNew: genChanged}) {
		t.Fatal("predicate must pass generation changes")
	}

	reconciler := newTestReconciler(t, oldObj)
	unrelatedCJ := &batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Namespace: "other", Name: "unrelated"}}
	if reqs := reconciler.requestsForTarget(context.Background(), unrelatedCJ); reqs != nil {
		t.Fatalf("expected unrelated CronJob to be ignored, got %#v", reqs)
	}

	// Status idempotency + >32 KiB message truncation.
	reconciler.Client = newTestReconciler(t, oldObj, testDeployment("source:v1")).Client
	reconcileOnce(t, reconciler)
	var first workloadsv1alpha1.WorkloadCronJob
	mustGet(t, reconciler.Client, client.ObjectKeyFromObject(oldObj), &first)
	reconcileOnce(t, reconciler)
	var second workloadsv1alpha1.WorkloadCronJob
	mustGet(t, reconciler.Client, client.ObjectKeyFromObject(oldObj), &second)
	if !equality.Semantic.DeepEqual(first.Status.LastSyncTime, second.Status.LastSyncTime) {
		t.Fatal("LastSyncTime changed on no-op reconcile")
	}
	if got := truncateConditionMessage(strings.Repeat("x", maxConditionMessageBytes+500)); len(got) != maxConditionMessageBytes {
		t.Fatalf("truncated message len = %d, want %d", len(got), maxConditionMessageBytes)
	}
}
