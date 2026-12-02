/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package config

import (
	"reflect"
	"strings"
	"testing"

	"github.com/grafana/beyla/v3/pkg/webhook/configmap"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
)

func TestWithConfigMapOverrides(t *testing.T) {
	base := SDKInject{
		ImageVersion:    "0",
		ImageVolumeRoot: "default",
	}

	t.Run("empty wire config keeps the default version", func(t *testing.T) {
		got := base.WithConfigMapOverrides(configmap.InjectConfig{})
		if got.ImageVersion != base.ImageVersion {
			t.Fatalf("ImageVersion = %q, want %q", got.ImageVersion, base.ImageVersion)
		}
	})

	t.Run("ImageVersion override wins when set; empty preserves default", func(t *testing.T) {
		got := base.WithConfigMapOverrides(configmap.InjectConfig{ImageVersion: "9"})
		if got.ImageVersion != "9" {
			t.Fatalf("ImageVersion = %q, want %q", got.ImageVersion, "9")
		}
		got = base.WithConfigMapOverrides(configmap.InjectConfig{ImageVersion: ""})
		if got.ImageVersion != base.ImageVersion {
			t.Fatalf("empty override should preserve default, got %q", got.ImageVersion)
		}
	})

	t.Run("source struct is not mutated", func(t *testing.T) {
		snapshot := base
		_ = base.WithConfigMapOverrides(configmap.InjectConfig{ImageVersion: "x"})
		if !reflect.DeepEqual(base, snapshot) {
			t.Fatalf("base was mutated by WithConfigMapOverrides")
		}
	})
}

func TestWithJavaExtensionOverrides(t *testing.T) {
	base := SDKInject{JavaExtensionImages: []string{"registry.example/default:v1"}}
	t.Run("rule images replace defaults in order", func(t *testing.T) {
		got := base.WithJavaExtensionOverrides(configmap.RuleConfig{Env: []corev1.EnvVar{{
			Name: JavaExtensionImagesEnv, Value: " registry.example/first:v1, ,registry.example/second:v2 ",
		}}})
		assert.Equal(t, []string{"registry.example/first:v1", "registry.example/second:v2"}, got.JavaExtensionImages)
		assert.Equal(t, []string{"registry.example/default:v1"}, base.JavaExtensionImages)
	})
	t.Run("explicit empty value disables defaults", func(t *testing.T) {
		got := base.WithJavaExtensionOverrides(configmap.RuleConfig{Env: []corev1.EnvVar{{Name: JavaExtensionImagesEnv}}})
		assert.Empty(t, got.JavaExtensionImages)
	})
	t.Run("last matching env value wins", func(t *testing.T) {
		rule := configmap.RuleConfig{Env: []corev1.EnvVar{
			{Name: JavaExtensionImagesEnv, Value: "registry.example/first:v1"},
			{Name: JavaExtensionImagesEnv, Value: "registry.example/last:v2"},
		}}
		got := base.WithJavaExtensionOverrides(rule)
		assert.Equal(t, []string{"registry.example/last:v2"}, got.JavaExtensionImages)
		assert.Equal(t, []string{"registry.example/default:v1"}, base.JavaExtensionImages)
	})
	t.Run("unrelated env leaves defaults", func(t *testing.T) {
		got := base.WithJavaExtensionOverrides(configmap.RuleConfig{Env: []corev1.EnvVar{{Name: "OTEL_EXPORTER_OTLP_ENDPOINT", Value: "http://collector"}}})
		assert.Equal(t, base.JavaExtensionImages, got.JavaExtensionImages)
	})
}

func TestPodConfigHash(t *testing.T) {
	t.Run("idempotency", func(t *testing.T) {
		assert.Equal(t,
			PodConfigHash(
				&SDKInject{ImageVolumeRoot: "foo/sdks", ImageVersion: "3.12"},
				&configmap.RuleConfig{Mode: configmap.ModeSkip}),
			PodConfigHash(
				&SDKInject{ImageVolumeRoot: "foo/sdks", ImageVersion: "3.12"},
				&configmap.RuleConfig{Mode: configmap.ModeSkip}))
	})
	t.Run("Java extension image changes hash", func(t *testing.T) {
		rule := &configmap.RuleConfig{Mode: configmap.ModeInstall}
		first := PodConfigHash(&SDKInject{ImageVolumeRoot: "foo/sdks", ImageVersion: "3.12", JavaExtensionImages: []string{"example/ext:v1"}}, rule)
		second := PodConfigHash(&SDKInject{ImageVolumeRoot: "foo/sdks", ImageVersion: "3.12", JavaExtensionImages: []string{"example/ext:v2"}}, rule)
		assert.NotEqual(t, first, second)
	})
	t.Run("per-rule Java extension image changes hash", func(t *testing.T) {
		cfg := &SDKInject{ImageVolumeRoot: "foo/sdks", ImageVersion: "3.12"}
		first := PodConfigHash(cfg, &configmap.RuleConfig{Env: []corev1.EnvVar{{Name: JavaExtensionImagesEnv, Value: "example/ext:v1"}}})
		second := PodConfigHash(cfg, &configmap.RuleConfig{Env: []corev1.EnvVar{{Name: JavaExtensionImagesEnv, Value: "example/ext:v2"}}})
		assert.NotEqual(t, first, second)
	})
	t.Run("config file changes hash", func(t *testing.T) {
		rule := &configmap.RuleConfig{Mode: configmap.ModeInstall}
		none := PodConfigHash(&SDKInject{ImageVolumeRoot: "foo/sdks", ImageVersion: "3.12"}, rule)
		first := PodConfigHash(&SDKInject{ImageVolumeRoot: "foo/sdks", ImageVersion: "3.12", ConfigFile: "file_format: \"1.0\"\n"}, rule)
		second := PodConfigHash(&SDKInject{ImageVolumeRoot: "foo/sdks", ImageVersion: "3.12", ConfigFile: "file_format: \"1.2\"\n"}, rule)
		assert.NotEqual(t, none, first)
		assert.NotEqual(t, first, second)
	})
	t.Run("no collisions", func(t *testing.T) {
		history := map[string]struct{}{
			PodConfigHash(
				&SDKInject{ImageVolumeRoot: "foo/sdks", ImageVersion: "3.12"},
				&configmap.RuleConfig{Mode: configmap.ModeSkip}): {},
		}
		v := PodConfigHash(
			&SDKInject{ImageVolumeRoot: "bar/sdks", ImageVersion: "3.12"},
			&configmap.RuleConfig{Mode: configmap.ModeSkip})
		assert.NotContains(t, history, v)
		history[v] = struct{}{}
		v = PodConfigHash(
			&SDKInject{ImageVolumeRoot: "bar/sdks", ImageVersion: "3.11"},
			&configmap.RuleConfig{Mode: configmap.ModeSkip})
		assert.NotContains(t, history, v)
		history[v] = struct{}{}
		v = PodConfigHash(
			&SDKInject{ImageVolumeRoot: "bar/sdks", ImageVersion: "3.11"},
			&configmap.RuleConfig{Mode: configmap.ModeInstall})
		assert.NotContains(t, history, v)
	})
}

func TestValidateConfigFile(t *testing.T) {
	for name, tc := range map[string]struct {
		doc     string
		wantErr bool
	}{
		"unset":          {doc: ""},
		"valid":          {doc: "file_format: \"1.0\"\nresource: {}\n"},
		"not yaml":       {doc: "file_format: [", wantErr: true},
		"not a mapping":  {doc: "- a\n- b\n", wantErr: true},
		"no file_format": {doc: "resource: {}\n", wantErr: true},
		"too large":      {doc: "file_format: \"1.0\"\n#" + strings.Repeat("x", MaxConfigFileBytes), wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			err := (&SDKInject{ConfigFile: tc.doc}).Validate()
			assert.Equal(t, tc.wantErr, err != nil, err)
		})
	}
}

func TestResolveRuleConfigDocument(t *testing.T) {
	const first = "file_format: '1.2'\n# first"
	const second = "file_format: '1.2'\n# second"
	rule := func(doc string) configmap.RuleConfig {
		return configmap.RuleConfig{Env: []corev1.EnvVar{{Name: ConfigDocumentEnv, Value: doc}}}
	}
	for _, fallback := range []string{"", "file_format: '1.0'"} {
		base := SDKInject{ConfigFile: fallback}
		hashes := map[string]bool{}
		for _, r := range []configmap.RuleConfig{rule(first), rule(second), {}} {
			cfg, err := base.ResolveRule(configmap.InjectConfig{}, r)
			if err != nil {
				t.Fatal(err)
			}
			expected := fallback
			if len(r.Env) > 0 {
				expected = r.Env[0].Value
			}
			assert.Equal(t, expected, cfg.ConfigFile)
			hashes[PodConfigHash(&cfg, &r)] = true
		}
		assert.Len(t, hashes, 3)
	}
	for _, doc := range []string{"[", "missing: format", strings.Repeat("x", MaxConfigFileBytes+1)} {
		_, err := (SDKInject{}).ResolveRule(configmap.InjectConfig{}, rule(doc))
		assert.Error(t, err)
	}
}

func TestResolveRuleAppliesConfigMapAndRuleOverrides(t *testing.T) {
	base := SDKInject{ImageVolumeRoot: "registry.example/img", ImageVersion: "1"}
	rule := configmap.RuleConfig{Env: configmap.EnvVars{{Name: JavaExtensionImagesEnv, Value: "registry.example/ext@sha256:abc"}}}

	got, err := base.ResolveRule(configmap.InjectConfig{ImageVersion: "2"}, rule)
	if err != nil {
		t.Fatal(err)
	}
	if got.ImageVersion != "2" {
		t.Errorf("ImageVersion=%q, want 2", got.ImageVersion)
	}
	if len(got.JavaExtensionImages) != 1 || got.JavaExtensionImages[0] != "registry.example/ext@sha256:abc" {
		t.Errorf("JavaExtensionImages=%v", got.JavaExtensionImages)
	}
	if PodConfigHash(&base, &rule) == PodConfigHash(&got, &rule) {
		t.Error("hash should differ once the rule's extension images are applied")
	}
}
