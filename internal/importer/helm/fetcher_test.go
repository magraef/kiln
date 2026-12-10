package helm

import "testing"

func TestResolveOCIRepositoryRef(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		repoRef  string
		chartRef string
		want     string
		wantErr  bool
	}{
		{
			name:     "direct oci chart uri",
			chartRef: "oci://quay.io/jetstack/charts/cert-manager",
			want:     "quay.io/jetstack/charts/cert-manager",
		},
		{
			name:     "direct oci chart uri with tag",
			chartRef: "oci://quay.io/jetstack/charts/cert-manager:v1.16.2",
			want:     "quay.io/jetstack/charts/cert-manager:v1.16.2",
		},
		{
			name:     "oci repo prefix plus chart name",
			repoRef:  "oci://quay.io/jetstack/charts",
			chartRef: "cert-manager",
			want:     "quay.io/jetstack/charts/cert-manager",
		},
		{
			name:     "oci repo already ending with chart name avoids duplication",
			repoRef:  "oci://quay.io/jetstack/charts/cert-manager",
			chartRef: "cert-manager",
			want:     "quay.io/jetstack/charts/cert-manager",
		},
		{
			name:     "oci repo with tag already ending with chart name",
			repoRef:  "oci://quay.io/jetstack/charts/cert-manager:v1.16.2",
			chartRef: "cert-manager",
			want:     "quay.io/jetstack/charts/cert-manager:v1.16.2",
		},
		{
			name:    "oci repo only",
			repoRef: "oci://quay.io/jetstack/charts/cert-manager/",
			want:    "quay.io/jetstack/charts/cert-manager",
		},
		{
			name:     "non oci fails",
			repoRef:  "https://charts.jetstack.io",
			chartRef: "cert-manager",
			wantErr:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := resolveOCIRepositoryRef(tc.repoRef, tc.chartRef)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveOCIRepositoryRef(%q, %q) unexpected error: %v", tc.repoRef, tc.chartRef, err)
			}
			if got != tc.want {
				t.Errorf("resolveOCIRepositoryRef(%q, %q) = %q, want %q", tc.repoRef, tc.chartRef, got, tc.want)
			}
		})
	}
}

func TestSelectOCITag(t *testing.T) {
	t.Parallel()

	tags := []string{"latest", "v1.15.3", "v1.16.0-alpha.1", "v1.16.2", "v1.17.0-rc.1", "v1.17.1"}

	t.Run("latest stable when constraint empty", func(t *testing.T) {
		t.Parallel()
		got, err := selectOCITag(tags, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "v1.17.1" {
			t.Errorf("got %q, want v1.17.1", got)
		}
	})

	t.Run("semver range constraint", func(t *testing.T) {
		t.Parallel()
		got, err := selectOCITag(tags, "^1.16.0 <1.17.0")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "v1.16.2" {
			t.Errorf("got %q, want v1.16.2", got)
		}
	})

	t.Run("exact version without v prefix matches v-prefixed tag", func(t *testing.T) {
		t.Parallel()
		got, err := selectOCITag(tags, "=1.16.2")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "v1.16.2" {
			t.Errorf("got %q, want v1.16.2", got)
		}
	})

	t.Run("skips prerelease when stable exists", func(t *testing.T) {
		t.Parallel()
		got, err := selectOCITag([]string{"v1.16.2", "v1.17.0-rc.1"}, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "v1.16.2" {
			t.Errorf("got %q, want v1.16.2", got)
		}
	})

	t.Run("falls back to prerelease when no stable tags exist", func(t *testing.T) {
		t.Parallel()
		got, err := selectOCITag([]string{"v1.17.0-alpha.1", "v1.17.0-rc.1"}, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "v1.17.0-rc.1" {
			t.Errorf("got %q, want v1.17.0-rc.1", got)
		}
	})
}
