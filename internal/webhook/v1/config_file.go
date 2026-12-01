package v1

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	configFileAnnotation          = "beyla.grafana.com/otel-config"
	configFileOwnershipAnnotation = "beyla.grafana.com/otel-config-ownership"
	configFileVolumeName          = "otel-config"
	configFileMountPath           = "/__otel_config__"
	configFileName                = "config.yaml"
	configFileEnv                 = "OTEL_CONFIG_FILE"
	configFilePath                = configFileMountPath + "/" + configFileName
)

// configFileState records which containers received the config mount and env,
// so a later admission removes only what the controller added.
type configFileState struct {
	Volume     bool     `json:"volume,omitempty"`
	Containers []string `json:"containers,omitempty"`
}

// reconcileConfigFile projects the controller-wide OpenTelemetry declarative
// config into the pod: the document is stored in a pod annotation and exposed to
// each container through a downward-API volume. A container that already sets
// OTEL_CONFIG_FILE keeps its own value. Warnings are returned for admission to
// surface.
func (pm *PodMutator) reconcileConfigFile(meta *metav1.ObjectMeta, spec *corev1.PodSpec) []string {
	warning := func(reason string) []string {
		return []string{"Declarative config could not be applied safely; existing settings were preserved: " + reason}
	}
	document := pm.Cfg.ConfigFile
	if document == "" && meta.Annotations[configFileOwnershipAnnotation] == "" {
		return nil
	}
	var old configFileState
	if raw := meta.Annotations[configFileOwnershipAnnotation]; raw != "" {
		if json.Unmarshal([]byte(raw), &old) != nil {
			return warning("ownership annotation is malformed")
		}
	}
	work := spec.DeepCopy()
	if !cleanupConfigFileState(work, old) {
		return warning("previously managed volume, mount or env was modified or the volume gained an unmanaged reference")
	}
	var warnings []string
	state := configFileState{}
	if document != "" {
		if slices.ContainsFunc(work.Volumes, func(v corev1.Volume) bool { return v.Name == configFileVolumeName }) {
			return warning("config volume name is already in use")
		}
		for i := range work.Containers {
			c := &work.Containers[i]
			if _, ok := findEnvVar(c, configFileEnv); ok {
				logger.Info("Kept container's own OTEL_CONFIG_FILE", "container", c.Name)
				continue
			}
			// envFrom keys are resolved by the kubelet. An explicit env entry
			// would override any matching key in the referenced source.
			if slices.ContainsFunc(c.EnvFrom, func(source corev1.EnvFromSource) bool {
				return source.Prefix != configFileEnv && strings.HasPrefix(configFileEnv, source.Prefix)
			}) {
				warnings = append(warnings, fmt.Sprintf("Skipped declarative config for container %q because envFrom may supply %s", c.Name, configFileEnv))
				continue
			}
			if slices.ContainsFunc(c.VolumeMounts, func(m corev1.VolumeMount) bool {
				return m.Name == configFileVolumeName || m.MountPath == configFileMountPath
			}) {
				return warning(fmt.Sprintf("container %q already has a mount at the config path", c.Name))
			}
			c.VolumeMounts = append(c.VolumeMounts, configFileMount())
			c.Env = append(c.Env, corev1.EnvVar{Name: configFileEnv, Value: configFilePath})
			state.Containers = append(state.Containers, c.Name)
		}
		if len(state.Containers) > 0 {
			work.Volumes = append(work.Volumes, configFileVolume())
			state.Volume = true
		}
	}
	if !state.Volume {
		if !old.Volume {
			return warnings
		}
		delete(meta.Annotations, configFileAnnotation)
		delete(meta.Annotations, configFileOwnershipAnnotation)
	} else {
		raw, err := json.Marshal(state)
		if err != nil {
			return warning("could not encode ownership state")
		}
		annotations := maps.Clone(meta.Annotations)
		if annotations == nil {
			annotations = make(map[string]string)
		}
		annotations[configFileAnnotation] = document
		annotations[configFileOwnershipAnnotation] = string(raw)
		if err := apivalidation.ValidateAnnotationsSize(annotations); err != nil {
			return warning(err.Error())
		}
		meta.Annotations = annotations
	}
	*spec = *work
	return warnings
}

func cleanupConfigFileState(spec *corev1.PodSpec, state configFileState) bool {
	for _, name := range state.Containers {
		c := javaExtensionContainer(spec, name)
		if c == nil {
			continue
		}
		m := slices.IndexFunc(c.VolumeMounts, func(m corev1.VolumeMount) bool {
			return m.Name == configFileVolumeName && m.MountPath == configFileMountPath && m.ReadOnly
		})
		e, ok := findEnvVar(c, configFileEnv)
		if m < 0 || !ok || c.Env[e].ValueFrom != nil || c.Env[e].Value != configFilePath {
			return false
		}
		c.VolumeMounts = slices.Delete(c.VolumeMounts, m, m+1)
		c.Env = slices.Delete(c.Env, e, e+1)
	}
	if state.Volume {
		i := slices.IndexFunc(spec.Volumes, func(v corev1.Volume) bool { return v.Name == configFileVolumeName })
		if i < 0 || !isConfigFileVolume(spec.Volumes[i]) || hasConfigFileVolumeReference(spec) {
			return false
		}
		spec.Volumes = slices.Delete(spec.Volumes, i, i+1)
	}
	return true
}

// The managed mounts have already been removed from the working copy.
func hasConfigFileVolumeReference(spec *corev1.PodSpec) bool {
	usesVolume := func(mounts []corev1.VolumeMount, devices []corev1.VolumeDevice) bool {
		return slices.ContainsFunc(mounts, func(m corev1.VolumeMount) bool { return m.Name == configFileVolumeName }) ||
			slices.ContainsFunc(devices, func(d corev1.VolumeDevice) bool { return d.Name == configFileVolumeName })
	}
	for _, containers := range [][]corev1.Container{spec.Containers, spec.InitContainers} {
		for i := range containers {
			if usesVolume(containers[i].VolumeMounts, containers[i].VolumeDevices) {
				return true
			}
		}
	}
	for i := range spec.EphemeralContainers {
		c := &spec.EphemeralContainers[i]
		if usesVolume(c.VolumeMounts, c.VolumeDevices) {
			return true
		}
	}
	return false
}

func configFileVolume() corev1.Volume {
	return corev1.Volume{Name: configFileVolumeName, VolumeSource: corev1.VolumeSource{DownwardAPI: &corev1.DownwardAPIVolumeSource{
		Items: []corev1.DownwardAPIVolumeFile{{
			Path:     configFileName,
			FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.annotations['" + configFileAnnotation + "']"},
		}},
	}}}
}

// isConfigFileVolume ignores fields the API server defaults (defaultMode,
// fieldRef.apiVersion), so a re-admitted spec still matches.
func isConfigFileVolume(v corev1.Volume) bool {
	want := configFileVolume().DownwardAPI.Items[0]
	d := v.DownwardAPI
	if d == nil || len(d.Items) != 1 || d.Items[0].FieldRef == nil {
		return false
	}
	return d.Items[0].Path == want.Path && d.Items[0].FieldRef.FieldPath == want.FieldRef.FieldPath
}

func configFileMount() corev1.VolumeMount {
	return corev1.VolumeMount{Name: configFileVolumeName, MountPath: configFileMountPath, ReadOnly: true}
}
