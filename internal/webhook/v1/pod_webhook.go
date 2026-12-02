/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package v1

import (
	"context"

	"github.com/grafana/beyla-k8s-injector/internal/config"
	corev1 "k8s.io/api/core/v1"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/grafana/beyla-k8s-injector/internal/podinfo"
	"github.com/grafana/beyla-k8s-injector/internal/registry"
)

// RequestRecorder records the outcome of one admission request. It is
// satisfied by *metrics.SDKInjectionMetrics; defined here as an interface so
// the webhook package does not import the metrics package (which in turn
// imports this one for pod classification). A nil recorder is a no-op.
type RequestRecorder interface {
	RecordRequest(namespace, workloadKind, workloadName, outcome string)
}

// Outcome values for beyla_sdk_injection_requests_total. They live here
// (not in metrics package) to avoid import cycle (see RequestRecorder).
const (
	OutcomeAnnotationLimit     = "annotation_limit"
	OutcomeSuccess             = "success"
	OutcomeNoMatchingSelector  = "no_matching_selector"
	OutcomeNoSDKConfig         = "no_sdk_config"
	OutcomeAlreadyInstrumented = "already_instrumented"
	OutcomeLDPreloadConflict   = "ld_preload_conflict"
)

// InjectedAnnotation marks every pod we mutate. Its value is the FNV
// digest of the matching configmap.RuleConfig and the resolved SDKInject
// (see config.PodConfigHash), so a later admission can tell whether the pod is
// already instrumented with the current config (skip) or with a stale one
// (re-instrument). Both the webhook and the controller use the annotation's
// presence to decide whether to evict a pre-existing pod for re-interception.
const (
	InjectedAnnotation = "beyla.grafana.com/inject"
)

var podlog = logf.Log.WithName("pod-webhook")

// SetupPodWebhookWithManager registers the mutating webhook for Pod. The
// reader is used to walk pod -> ReplicaSet -> Deployment when a rule
// targets a Deployment. mutator may be nil — in that case the webhook only
// records a match log line and does not mutate (useful when no SDK config
// has been provided).
func SetupPodWebhookWithManager(mgr ctrl.Manager, reg *registry.Registry, reader client.Reader, mutator *PodMutator, recorder RequestRecorder) error {
	defaulter := &PodCustomDefaulter{Registry: reg, Reader: reader, Mutator: mutator, Metrics: recorder}
	handler := admission.WithDefaulter[*corev1.Pod](mgr.GetScheme(), defaulter)
	mgr.GetWebhookServer().Register(podWebhookPath, &webhook.Admission{Handler: newWarningAdmissionHandler(handler.Handler)})
	return nil
}

const podWebhookPath = "/mutate--v1-pod"

// failurePolicy=Ignore is deliberate: a broken injector must not block pod
// creation cluster-wide. The controller's own namespace must also be excluded
// at install time via namespaceSelector to avoid a self-deadlock if the
// injector pod is itself recreated while the webhook is failing.
//
// +kubebuilder:webhook:path=/mutate--v1-pod,mutating=true,failurePolicy=ignore,sideEffects=None,groups="",resources=pods,verbs=create,versions=v1,name=mpod-v1.beyla.grafana.com,admissionReviewVersions=v1

// PodCustomDefaulter applies the OTel SDK auto-instrumentation to pods that
// match a registry rule.
type PodCustomDefaulter struct {
	Registry *registry.Registry
	Reader   client.Reader
	// Mutator is nil when the operator runs without an SDK config; in that
	// mode the webhook is a no-op even for matching pods.
	Mutator *PodMutator
	// Metrics records admission outcomes. Optional; nil is a no-op.
	Metrics RequestRecorder
}

func (d *PodCustomDefaulter) recordOutcome(info registry.PodInfo, outcome string) {
	if d.Metrics == nil {
		return
	}
	kind, name := podinfo.Workload(info)
	d.Metrics.RecordRequest(info.Namespace, kind, name, outcome)
}

func (d *PodCustomDefaulter) Default(ctx context.Context, obj *corev1.Pod) error {
	podlog.Info("admission received", "namespace", obj.Namespace, "name", obj.Name, "generateName", obj.GenerateName)
	info := podinfo.Resolve(ctx, d.Reader, obj)
	rule, cmCfg, ok := d.Registry.Match(info)
	if !ok {
		podlog.Info("no rule matched; skipping", "namespace", obj.Namespace, "name", obj.Name)
		d.recordOutcome(info, OutcomeNoMatchingSelector)
		return nil
	}

	// Per-request mutator with the ConfigMap's image-version override (if any)
	// layered on top of the controller-wide SDK defaults. Mutator methods are
	// pm.Cfg-driven, so a shallow copy is enough to scope the override. Compute
	// the resolved config hash up front: it depends on both the (possibly
	// overridden) SDK config and the matched rule, and both the config-skew check
	// and the annotation we stamp need it.
	mutator := *d.Mutator
	effective, err := mutator.Cfg.ResolveRule(cmCfg, rule.Config)
	if err != nil {
		addAdmissionWarnings(ctx, obj, []string{"Skipping instrumentation: " + err.Error()})
		return nil
	}
	mutator.Cfg = effective
	if len(mutator.Cfg.JavaExtensionImages) > 0 && mutator.Cfg.InjectionMode != config.InjectionModeImage {
		addAdmissionWarnings(ctx, obj, []string{"Java extension images will not be injected: image injection mode (Kubernetes 1.35+) is required"})
	}

	if mutator.Cfg.ImageVersion == "" {
		podlog.Info("pod matches but no SDK config loaded; skipping injection",
			"namespace", obj.Namespace, "name", obj.Name)
		d.recordOutcome(info, OutcomeNoSDKConfig)
		return nil
	}

	wantHash := config.PodConfigHash(&mutator.Cfg, &rule.Config)

	if IsInstrumentedWithWantedConfig(&obj.Spec, &obj.ObjectMeta, wantHash) {
		podlog.Info("already instrumented at current SDK config; skipping",
			"namespace", obj.Namespace, "name", obj.Name, "configHash", wantHash)
		d.recordOutcome(info, OutcomeAlreadyInstrumented)
		return nil
	}
	if PreloadsSomethingElse(obj) {
		podlog.Info("skipping injection: pod has a conflicting LD_PRELOAD",
			"namespace", obj.Namespace, "name", obj.Name)
		d.recordOutcome(info, OutcomeLDPreloadConflict)
		return nil
	}

	bpfRule, spanMetrics := d.Registry.BPFGeneratesSpanMetrics(info)

	if spanMetrics {
		podlog.Info("Beyla generates span metrics for pod; setting span.metrics.skip", "namespace", obj.Namespace, "name", obj.Name, "rule", bpfRule)
	}

	// Mounts the volume as an image on k8s 1.35+, or as an ephemeral emptyDir
	// volume on older k8s.
	updated := obj.DeepCopy()
	mutator.mountVolume(&updated.Spec)
	for i := range updated.Spec.Containers {
		mutator.instrumentContainer(&updated.ObjectMeta, &updated.Spec.Containers[i], rule.Config.Env, spanMetrics)
	}
	if updated.Annotations == nil {
		updated.Annotations = map[string]string{}
	}
	updated.Annotations[InjectedAnnotation] = wantHash

	warnings := mutator.reconcileJavaExtensions(&updated.ObjectMeta, &updated.Spec, rule.Config.Env)
	warnings = append(warnings, mutator.reconcileConfigFile(&updated.ObjectMeta, &updated.Spec)...)
	// Init containers are intentionally left uninstrumented.
	// Add the copy init container if we are running on k8s older than 1.35.
	// If InjectionModeImage is used, this is a no-op.
	mutator.addCopyInitContainerIfNeeded(&updated.Spec)

	if err := apivalidation.ValidateAnnotationsSize(updated.Annotations); err != nil {
		addAdmissionWarnings(ctx, obj, append(warnings, "Skipped SDK injection: "+err.Error()))
		d.recordOutcome(info, OutcomeAnnotationLimit)
		return nil
	}
	*obj = *updated
	addAdmissionWarnings(ctx, obj, warnings)
	podlog.Info("instrumented pod", "namespace", obj.Namespace, "name", obj.Name)
	d.recordOutcome(info, OutcomeSuccess)
	return nil
}
