package v1

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/grafana/beyla-k8s-injector/internal/config"
	"github.com/grafana/beyla-k8s-injector/internal/registry"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

const testConfigFile = `file_format: "1.2"
resource:
  attributes:
    - name: config.source
      value: ihub-declarative
tracer_provider:
  processors:
    - batch:
        exporter:
          otlp_http:
            endpoint: ${OTEL_EXPORTER_OTLP_ENDPOINT}/v1/traces
`

func configMutator(document string) *PodMutator {
	return &PodMutator{Cfg: config.SDKInject{InjectionMode: config.InjectionModeImage, ConfigFile: document}}
}

func assertConfigFileApplied(t *testing.T, meta *metav1.ObjectMeta, c *corev1.Container) {
	t.Helper()
	if meta.Annotations[configFileAnnotation] != testConfigFile {
		t.Fatalf("config annotation = %q", meta.Annotations[configFileAnnotation])
	}
	if i, ok := findEnvVar(c, configFileEnv); !ok || c.Env[i].Value != configFilePath {
		t.Fatalf("container %q env = %v", c.Name, c.Env)
	}
	if len(c.VolumeMounts) != 1 || !reflect.DeepEqual(c.VolumeMounts[0], configFileMount()) {
		t.Fatalf("container %q mounts = %v", c.Name, c.VolumeMounts)
	}
}

func TestReconcileConfigFileAppliesIdempotentlyAndRemoves(t *testing.T) {
	pm := configMutator(testConfigFile)
	meta := &metav1.ObjectMeta{Annotations: map[string]string{"keep": "me"}}
	spec := &corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}, {Name: "sidecar"}}, Volumes: []corev1.Volume{{Name: "data"}}}
	if w := pm.reconcileConfigFile(meta, spec); len(w) > 0 {
		t.Fatal(w)
	}
	for i := range spec.Containers {
		assertConfigFileApplied(t, meta, &spec.Containers[i])
	}
	if len(spec.Volumes) != 2 || spec.Volumes[1].Name != configFileVolumeName || !isConfigFileVolume(spec.Volumes[1]) {
		t.Fatal(spec.Volumes)
	}
	var state configFileState
	if err := json.Unmarshal([]byte(meta.Annotations[configFileOwnershipAnnotation]), &state); err != nil || !state.Volume || len(state.Containers) != 2 {
		t.Fatal(meta.Annotations[configFileOwnershipAnnotation], err)
	}

	before, _ := json.Marshal(struct{ M, S any }{meta, spec})
	if w := pm.reconcileConfigFile(meta, spec); len(w) > 0 {
		t.Fatal(w)
	}
	after, _ := json.Marshal(struct{ M, S any }{meta, spec})
	if string(before) != string(after) {
		t.Fatalf("not idempotent\n%s\n%s", before, after)
	}

	pm.Cfg.ConfigFile = ""
	if w := pm.reconcileConfigFile(meta, spec); len(w) > 0 {
		t.Fatal(w)
	}
	if len(spec.Volumes) != 1 || spec.Volumes[0].Name != "data" {
		t.Fatal(spec.Volumes)
	}
	for _, c := range spec.Containers {
		if len(c.Env) != 0 || len(c.VolumeMounts) != 0 {
			t.Fatal(c)
		}
	}
	if len(meta.Annotations) != 1 || meta.Annotations["keep"] != "me" {
		t.Fatal(meta.Annotations)
	}
}

func TestReconcileConfigFileNoopWhenUnset(t *testing.T) {
	meta := &metav1.ObjectMeta{}
	spec := &corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}}
	if w := configMutator("").reconcileConfigFile(meta, spec); len(w) > 0 {
		t.Fatal(w)
	}
	if meta.Annotations != nil || len(spec.Volumes) != 0 || len(spec.Containers[0].Env) != 0 {
		t.Fatal(meta, spec)
	}
}

func TestReconcileConfigFileKeepsWorkloadConfigFile(t *testing.T) {
	pm := configMutator(testConfigFile)
	own := corev1.EnvVar{Name: configFileEnv, Value: "/etc/otel/config.yaml"}

	meta := &metav1.ObjectMeta{}
	spec := &corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Env: []corev1.EnvVar{own}}, {Name: "other"}}}
	if w := pm.reconcileConfigFile(meta, spec); len(w) > 0 {
		t.Fatal(w)
	}
	if c := spec.Containers[0]; len(c.Env) != 1 || !reflect.DeepEqual(c.Env[0], own) || len(c.VolumeMounts) != 0 {
		t.Fatal(c)
	}
	assertConfigFileApplied(t, meta, &spec.Containers[1])

	// With every container setting its own file, nothing is added.
	meta = &metav1.ObjectMeta{}
	spec = &corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Env: []corev1.EnvVar{own}}}}
	if w := pm.reconcileConfigFile(meta, spec); len(w) > 0 {
		t.Fatal(w)
	}
	if len(meta.Annotations) != 0 || len(spec.Volumes) != 0 {
		t.Fatal(meta, spec)
	}
}

func TestReconcileConfigFileCleansUpAPIDefaultedVolume(t *testing.T) {
	pm := configMutator(testConfigFile)
	meta := &metav1.ObjectMeta{}
	spec := &corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}}
	if w := pm.reconcileConfigFile(meta, spec); len(w) > 0 {
		t.Fatal(w)
	}
	// What a stored pod looks like after API-server defaulting.
	spec.Volumes[0].DownwardAPI.DefaultMode = ptr.To[int32](0o644)
	spec.Volumes[0].DownwardAPI.Items[0].FieldRef.APIVersion = "v1"
	pm.Cfg.ConfigFile = ""
	if w := pm.reconcileConfigFile(meta, spec); len(w) > 0 {
		t.Fatal(w)
	}
	if len(spec.Volumes) != 0 || len(spec.Containers[0].Env) != 0 {
		t.Fatal(spec)
	}
}

func TestReconcileConfigFilePreservesSpecOnConflict(t *testing.T) {
	pm := configMutator(testConfigFile)
	tests := map[string]struct {
		meta *metav1.ObjectMeta
		spec *corev1.PodSpec
	}{
		"malformed ownership": {
			meta: &metav1.ObjectMeta{Annotations: map[string]string{configFileOwnershipAnnotation: "{"}},
			spec: &corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
		},
		"volume name in use": {
			meta: &metav1.ObjectMeta{},
			spec: &corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}, Volumes: []corev1.Volume{{Name: configFileVolumeName}}},
		},
		"mount path in use": {
			meta: &metav1.ObjectMeta{},
			spec: &corev1.PodSpec{Containers: []corev1.Container{{Name: "app", VolumeMounts: []corev1.VolumeMount{{Name: "x", MountPath: configFileMountPath}}}}},
		},
		"owned env modified": {
			meta: &metav1.ObjectMeta{Annotations: map[string]string{configFileOwnershipAnnotation: `{"volume":true,"containers":["app"]}`}},
			spec: &corev1.PodSpec{
				Containers: []corev1.Container{{Name: "app", Env: []corev1.EnvVar{{Name: configFileEnv, Value: "/elsewhere"}}, VolumeMounts: []corev1.VolumeMount{configFileMount()}}},
				Volumes:    []corev1.Volume{configFileVolume()},
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			before, _ := json.Marshal(struct{ M, S any }{tc.meta, tc.spec})
			if w := pm.reconcileConfigFile(tc.meta, tc.spec); len(w) == 0 {
				t.Fatal("expected warning")
			}
			after, _ := json.Marshal(struct{ M, S any }{tc.meta, tc.spec})
			if string(before) != string(after) {
				t.Fatalf("spec changed\n%s\n%s", before, after)
			}
		})
	}
}

func TestDefaultDeliversConfigFileInBothInjectionModes(t *testing.T) {
	for _, mode := range []config.InjectionMode{config.InjectionModeImage, config.InjectionModeInitContainer} {
		t.Run(string(mode), func(t *testing.T) {
			cfg := config.SDKInject{ImageVolumeRoot: "ghcr.io/grafana/beyla/inject-sdk-image", ImageVersion: "2026.11.12.0", InjectionMode: mode, ConfigFile: testConfigFile}
			cfg.SetDefaults()
			d := &PodCustomDefaulter{Registry: matchAll(), Mutator: &PodMutator{Cfg: cfg}}
			pod := outcomePod("app", nil, nil)
			if err := d.Default(context.Background(), pod); err != nil {
				t.Fatal(err)
			}
			c := &pod.Spec.Containers[0]
			if i, ok := findEnvVar(c, configFileEnv); !ok || c.Env[i].Value != configFilePath {
				t.Fatal(c.Env)
			}
			if pod.Annotations[configFileAnnotation] != testConfigFile {
				t.Fatal(pod.Annotations)
			}
			without := cfg
			without.ConfigFile = ""
			rule, _, _ := matchAll().Match(registry.PodInfo{Namespace: outcomeTestNS, Name: pod.Name})
			if pod.Annotations[InjectedAnnotation] == config.PodConfigHash(&without, &rule.Config) {
				t.Fatal("hash does not include the config file")
			}
		})
	}
}
