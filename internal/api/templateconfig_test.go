package api

import (
	"testing"
)

const configTestDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestConfigParsesPlatformTemplates(t *testing.T) {
	t.Setenv("ORRERY_DATABASE_URL", "postgres://x")
	setTestOIDCEnv(t)
	t.Setenv("ORRERY_PLATFORM_TEMPLATES", "default=alpine@"+configTestDigest+", tools=ghcr.io/acme/tools@"+configTestDigest)
	t.Setenv("ORRERY_DEFAULT_TEMPLATE", "default")
	t.Setenv("ORRERY_DEFAULT_GPU_TEMPLATE", "tools")
	cfg, err := ConfigFromEnv()
	if err != nil {
		t.Fatalf("ConfigFromEnv: %v", err)
	}
	if len(cfg.PlatformTemplates) != 2 {
		t.Fatalf("PlatformTemplates = %+v", cfg.PlatformTemplates)
	}
	if cfg.PlatformTemplates[0].Name != "default" || cfg.PlatformTemplates[0].Ref != "alpine@"+configTestDigest ||
		cfg.PlatformTemplates[0].Description != "" {
		t.Fatalf("first platform Template = %+v", cfg.PlatformTemplates[0])
	}
	if cfg.PlatformTemplates[1].Name != "tools" || cfg.PlatformTemplates[1].Ref != "ghcr.io/acme/tools@"+configTestDigest {
		t.Fatalf("second platform Template = %+v", cfg.PlatformTemplates[1])
	}
	if cfg.DefaultTemplate != "default" {
		t.Fatalf("DefaultTemplate = %q", cfg.DefaultTemplate)
	}
	if cfg.DefaultGPUTemplate != "tools" {
		t.Fatalf("DefaultGPUTemplate = %q", cfg.DefaultGPUTemplate)
	}
}

func TestConfigRejectsBadPlatformTemplates(t *testing.T) {
	for _, tc := range []struct {
		name     string
		platform string
		def      string
		gpuDef   string
	}{
		{"missing equals", "default" + configTestDigest, "", ""},
		{"tag only", "default=alpine:3.22", "", ""},
		{"duplicate name", "default=alpine@" + configTestDigest + ",default=busybox@" + configTestDigest, "", ""},
		{"bad name", "Default=alpine@" + configTestDigest, "", ""},
		{"default not listed", "default=alpine@" + configTestDigest, "other", ""},
		{"GPU default not listed", "default=alpine@" + configTestDigest, "", "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ORRERY_DATABASE_URL", "postgres://x")
			setTestOIDCEnv(t)
			t.Setenv("ORRERY_PLATFORM_TEMPLATES", tc.platform)
			t.Setenv("ORRERY_DEFAULT_TEMPLATE", tc.def)
			t.Setenv("ORRERY_DEFAULT_GPU_TEMPLATE", tc.gpuDef)
			if _, err := ConfigFromEnv(); err == nil {
				t.Fatal("ConfigFromEnv accepted a bad platform Template configuration")
			}
		})
	}
}

func TestConfigRegistryPushAddress(t *testing.T) {
	t.Setenv("ORRERY_DATABASE_URL", "postgres://x")
	setTestOIDCEnv(t)
	t.Setenv("ORRERY_REGISTRY_ADDR", "127.0.0.1:15000")
	t.Setenv("ORRERY_REGISTRY_PUSH_ADDR", "")
	cfg, err := ConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RegistryPushAddr != "127.0.0.1:15000" {
		t.Fatalf("RegistryPushAddr = %q, defaults to ORRERY_REGISTRY_ADDR", cfg.RegistryPushAddr)
	}
	// The Node-reachable credential document must also resolve the address the
	// Control Plane pushes to, or the platform import cannot authenticate.
	t.Setenv("ORRERY_REGISTRY_PUSH_ADDR", "host.docker.internal:15000")
	t.Setenv("ORRERY_REGISTRY_CREDENTIAL", `{"auths":{"127.0.0.1:15000":{"auth":"b3JyZXJ5OnNlY3JldA=="}}}`)
	cfg, err = ConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RegistryCredentialDoc == nil {
		t.Fatal("the credential is missing")
	}
	if _, ok := cfg.RegistryCredentialDoc.Get("host.docker.internal:15000"); !ok {
		t.Fatal("the credential does not resolve the push address")
	}
}

func TestDefaultTemplateForGPUCount(t *testing.T) {
	both := Config{DefaultTemplate: "ubuntu-24.04", DefaultGPUTemplate: "cuda-12.8-ubuntu-24.04"}
	cpuOnly := Config{DefaultTemplate: "ubuntu-24.04"}
	for _, tc := range []struct {
		name string
		cfg  Config
		gpus int32
		want string
	}{
		{"CPU create uses default", both, 0, "ubuntu-24.04"},
		{"GPU create uses default_gpu", both, 2, "cuda-12.8-ubuntu-24.04"},
		{"GPU create falls back to default", cpuOnly, 1, "ubuntu-24.04"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cfg.defaultTemplateFor(tc.gpus); got != tc.want {
				t.Fatalf("defaultTemplateFor(%d) = %q, want %q", tc.gpus, got, tc.want)
			}
		})
	}
}
