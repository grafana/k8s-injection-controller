package config

import (
	"encoding"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"regexp"
	"strconv"
	"strings"

	bservices "github.com/grafana/beyla/v3/pkg/services"
	"github.com/grafana/beyla/v3/pkg/webhook/configmap"
	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/version"
)

// JavaExtensionImagesEnv is an optional Beyla per-rule config.env entry. Its
// comma-separated value contains OCI image references with extension JARs
// under /extensions. The controller consumes it rather than passing it to the
// application container.
const JavaExtensionImagesEnv = "OTEL_INJECTOR_JAVA_EXTENSION_IMAGES"

// InjectionMode selects how the SDK auto-instrumentation payload is delivered
// into instrumented pods.
type InjectionMode string

const (
	// InjectionModeImage mounts the SDK image directly via a Kubernetes
	// ImageVolumeSource. Requires k8s 1.35+.
	InjectionModeImage InjectionMode = "image"
	// InjectionModeInitContainer provisions an ephemeral emptyDir volume and
	// adds an init container that copies the SDK payload into it. Works on
	// clusters older than 1.35 that lack ImageVolumeSource support.
	InjectionModeInitContainer InjectionMode = "init_container"
	// InjectionModeAuto resolves to InjectionModeImage on k8s 1.35+ and
	// InjectionModeInitContainer for older versions. The check runs once at controller
	// boot against the cluster's reported server version.
	InjectionModeAuto InjectionMode = "auto"
)

type SDKInject struct {
	// Option to disable automatic bouncing of pods, it will be
	// a responsibility of the end-user to bounce the pods to be instrumented
	NoAutoRestart bool `yaml:"disable_auto_restart"`
	// Version tag of the SDK OCI image. Required. Combined with ImageVolumeRoot
	// to form the image reference used by both injection modes (mounted
	// directly via ImageVolumeSource, or run as the copy init container).
	ImageVersion string `yaml:"image_version"`
	// OCI image repository carrying the SDK payload. This configuration appends
	// the version info supplied by Beyla's config maps or as a direct
	// controller configuration option. See InjectionMode for how it is used.
	ImageVolumeRoot string `yaml:"image_volume_root"`
	// JavaExtensionImages are OCI image references containing upstream
	// OpenTelemetry Java agent extensions under /extensions. They are mounted
	// read-only using Kubernetes ImageVolumeSource and require image-volume
	// support; init-container mode is not supported.
	JavaExtensionImages []string `yaml:"java_extension_images"`
	// ConfigFile is an OpenTelemetry declarative configuration document
	// delivered to every injected container through a pod annotation and a
	// downward-API volume, and selected with OTEL_CONFIG_FILE. Under a config
	// file SDKs ignore the env vars Beyla injects, so the document should
	// reference them, e.g. ${OTEL_EXPORTER_OTLP_ENDPOINT}.
	ConfigFile string `yaml:"config_file"`
	// Resource attributes related settings
	Resources configmap.SDKResource `yaml:"resources"`
	// List of enabled SDK auto-instrumentations. Can be used to disable specific
	// language instrumentations.
	EnabledSDKs []bservices.InstrumentableType `yaml:"enabled_sdks"`
	// InjectionMode selects how the SDK payload is delivered into pods:
	// "image" (direct ImageVolumeSource, k8s 1.35+), "init_container"
	// (ephemeral volume populated by a copy init container) or "auto"
	// (resolved at boot from the cluster's server version). Defaults to "auto".
	InjectionMode InjectionMode `yaml:"injection_mode"`
	// Enables injection debugging
	Debug bool `yaml:"debug"`
}

// MaxConfigFileBytes bounds ConfigFile. It travels as a pod annotation,
// and all annotations on an object share a 256 KiB limit.
const MaxConfigFileBytes = 64 * 1024

const DefaultImageVolumeRoot = "ghcr.io/grafana/beyla/inject-sdk-image"

// EphemeralVolumeSize bounds the emptyDir volume provisioned in
// init-container mode. 500Mi leaves some amount of headroom, since
// the actual current image size is a bit less than 200Mi.
const EphemeralVolumeSize = "500Mi"

// SetDefaults populates zero-value fields with their defaults.
// Call this after unmarshalling from YAML or constructing an empty SDKInject.
func (s *SDKInject) SetDefaults() {
	if s.ImageVolumeRoot == "" {
		s.ImageVolumeRoot = DefaultImageVolumeRoot
	}
	if s.InjectionMode == "" {
		s.InjectionMode = InjectionModeAuto
	}
	if s.EnabledSDKs == nil {
		for _, lang := range []string{"java", "dotnet", "nodejs", "python"} {
			if t, err := bservices.ParseInstrumentableType(lang); err == nil {
				s.EnabledSDKs = append(s.EnabledSDKs, bservices.InstrumentableType{InstrumentableType: t})
			}
		}
	}
}

// Validate reports configuration that cannot be applied to pods.
func (s *SDKInject) Validate() error {
	if s.ConfigFile == "" {
		return nil
	}
	if len(s.ConfigFile) > MaxConfigFileBytes {
		return fmt.Errorf("config_file is %d bytes, limit is %d", len(s.ConfigFile), MaxConfigFileBytes)
	}
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(s.ConfigFile), &doc); err != nil {
		return fmt.Errorf("config_file is not a YAML mapping: %w", err)
	}
	if _, ok := doc["file_format"]; !ok {
		return errors.New("config_file has no file_format")
	}
	return nil
}

func (s *SDKInject) ImageVolumePath() string {
	return s.ImageVolumeRoot + ":" + s.ImageVersion
}

// versionRegex extracts the major and minor components from a version
// string such as "v1.31.5-gke.1234" or "1.29.0".
var versionRegex = regexp.MustCompile(`^v?(\d+)\.(\d+)`)

// ParseServerVersion extracts the integer major and minor version from the
// cluster's reported server version. It first tries the dedicated Major/Minor
// fields (trimming non-numeric suffixes like the "31+" some managed providers
// report), falling back to parsing version when those are unusable.
func ParseServerVersion(info *version.Info) (major, minor int, err error) {
	major, errMajor := parseVersionComponent(info.Major)
	minor, errMinor := parseVersionComponent(info.Minor)
	if errMajor == nil && errMinor == nil {
		return major, minor, nil
	}

	if m := versionRegex.FindStringSubmatch(info.GitVersion); m != nil {
		major, _ = strconv.Atoi(m[1])
		minor, _ = strconv.Atoi(m[2])
		return major, minor, nil
	}

	return 0, 0, fmt.Errorf("cannot parse server version: major=%q minor=%q gitVersion=%q",
		info.Major, info.Minor, info.GitVersion)
}

// parseVersionComponent parses a version component, tolerating a trailing
// non-numeric suffix (e.g. the "+" in the "31+" minor that GKE reports).
func parseVersionComponent(s string) (int, error) {
	s = strings.TrimRight(s, "+")
	return strconv.Atoi(s)
}

// SupportsImageVolume reports whether the given server version supports the
// Kubernetes ImageVolumeSource, which graduated to beta (on by default) in
// 1.35.
// https://kubernetes.io/blog/2025/04/29/kubernetes-v1-33-image-volume-beta/
// https://kubernetes.io/blog/2025/12/17/kubernetes-v1-35-release/
func SupportsImageVolume(major, minor int) bool {
	return major > 1 || (major == 1 && minor >= 35)
}

// WithConfigMapOverrides returns a copy of s with any per-ConfigMap overrides
// from cfg applied on top. The merged Beyla webhook config (#2819) carries only
// the image version at the InjectConfig level; all per-rule instrumentation
// config now travels as env vars in each Rule.Config.Env. A zero/empty
// ImageVersion is treated as "no override" and leaves the controller default in
// place.
func (s SDKInject) WithConfigMapOverrides(cfg configmap.InjectConfig) SDKInject {
	out := s
	if cfg.ImageVersion != "" {
		out.ImageVersion = cfg.ImageVersion
	}
	return out
}

// WithJavaExtensionOverrides applies Java extension image references supplied through
// the matched Beyla rule's existing config.env path. An explicitly present,
// empty value disables controller-wide extension images for that rule.
func (s SDKInject) WithJavaExtensionOverrides(rule configmap.RuleConfig) SDKInject {
	out := s
	for _, env := range rule.Env {
		if env.Name != JavaExtensionImagesEnv {
			continue
		}
		out.JavaExtensionImages = nil
		for image := range strings.SplitSeq(env.Value, ",") {
			image = strings.TrimSpace(image)
			if image != "" {
				out.JavaExtensionImages = append(out.JavaExtensionImages, image)
			}
		}
	}
	return out
}

// ConfigDocumentEnv carries literal OpenTelemetry YAML on a matched install rule.
const ConfigDocumentEnv = "OTEL_INJECTOR_CONFIG_DOCUMENT"

// ResolveRule returns the SDK config actually applied to a pod matched by rule in
// a ConfigMap carrying cm: the controller defaults with ConfigMap-level and
// per-rule overrides layered on top. The webhook, the restart controller and the
// metrics collector must all use it so the hash they compute for a pod agrees.
func (s SDKInject) ResolveRule(cm configmap.InjectConfig, rule configmap.RuleConfig) (SDKInject, error) {
	effective := s.WithConfigMapOverrides(cm).WithJavaExtensionOverrides(rule)
	seen := false
	for _, entry := range rule.Env {
		if entry.Name != ConfigDocumentEnv {
			continue
		}
		if seen || entry.ValueFrom != nil {
			return SDKInject{}, fmt.Errorf("%s requires a single literal value", ConfigDocumentEnv)
		}
		seen = true
		if entry.Value != "" {
			effective.ConfigFile = entry.Value
			if err := effective.Validate(); err != nil {
				return SDKInject{}, err
			}
		}
	}
	return effective, nil
}

// PodConfigHash uses FNV to hash the configuration that is going to be applied to a given Pod.
// Returns a base32 string that is used to detect configuration changes and decide whether a Pod needs to
// be restarted.
func PodConfigHash(cfg *SDKInject, match *configmap.RuleConfig) string {

	// we pretend to "concat" the hashing of both RuleConfig and SDKInject
	// however there is no direct way like
	//
	// hash := match.Hash()
	// hash.Write(cfg.ImageVolumePath)
	//
	// So we take some intermediate steps to keep a strong hashing

	ruleConfigHash := match.Hash()

	accum := fnv.New64a()
	// Seed the FNV-1a accumulator with the per-rule config hash. fnv documents
	// that its hashes implement encoding.BinaryUnmarshaler; the wire format for a
	// 64-bit FNV-1a state is the magic prefix "fnv\x04" followed by the 8-byte
	// big-endian state, so unmarshalling that sets the internal state to rcHash.
	seed := binary.BigEndian.AppendUint64([]byte("fnv\x04"), ruleConfigHash)
	if err := accum.(encoding.BinaryUnmarshaler).UnmarshalBinary(seed); err != nil {
		panic(err)
	}
	accum.Write([]byte(cfg.ImageVolumePath()))
	for _, image := range cfg.JavaExtensionImages {
		accum.Write([]byte{0})
		accum.Write([]byte(image))
	}
	// Only hashed when set, so enabling the feature doesn't restart every
	// instrumented workload on upgrade.
	if cfg.ConfigFile != "" {
		accum.Write([]byte{1})
		accum.Write([]byte(cfg.ConfigFile))
	}

	return strconv.FormatUint(accum.Sum64(), 32)
}
