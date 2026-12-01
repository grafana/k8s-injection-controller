package v1

import (
	"encoding/json"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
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
		return warning("previously managed volume, mount or env was modified")
	}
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
	if meta.Annotations == nil {
		meta.Annotations = map[string]string{}
	}
	if !state.Volume {
		delete(meta.Annotations, configFileAnnotation)
		delete(meta.Annotations, configFileOwnershipAnnotation)
	} else {
		raw, err := json.Marshal(state)
		if err != nil {
			return warning("could not encode ownership state")
		}
		meta.Annotations[configFileAnnotation] = document
		meta.Annotations[configFileOwnershipAnnotation] = string(raw)
	}
	*spec = *work
	return nil
}

func cleanupConfigFileState(spec *corev1.PodSpec, state configFileState) bool {
	if state.Volume {
		i := slices.IndexFunc(spec.Volumes, func(v corev1.Volume) bool { return v.Name == configFileVolumeName })
		if i < 0 || !isConfigFileVolume(spec.Volumes[i]) {
			return false
		}
		spec.Volumes = slices.Delete(spec.Volumes, i, i+1)
	}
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
	return true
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
