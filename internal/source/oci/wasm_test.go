package oci_test

import (
	"bytes"
	"context"
	"errors"
	"net/url"
	"testing"

	"github.com/magraef/kiln/internal/source/oci"
)

func TestClient_PushPullWasmRoundTrip(t *testing.T) {
	t.Parallel()

	srv := newMemoryOCIRegistry(t)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := oci.NewClient(oci.ClientOptions{
		PlainHTTP:  true,
		HTTPClient: srv.Client(),
	})

	// Minimal valid WebAssembly binary header + version 1.
	wasmBytes := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}

	for _, useGzip := range []bool{false, true} {
		tag := "v1.0.0"
		if useGzip {
			tag = "v1.0.0-gz"
		}
		ref := u.Host + "/acme/kiln-fn/add-label:" + tag

		pushRes, err := client.PushWasm(context.Background(), wasmBytes, ref, oci.PushWasmOptions{
			Name:     "add-label",
			Revision: "abc123",
			Gzip:     useGzip,
		})
		if err != nil {
			t.Fatalf("PushWasm(gzip=%v): %v", useGzip, err)
		}

		pullRes, err := client.PullWasm(context.Background(), u.Host+"/acme/kiln-fn/add-label@"+pushRes.Digest, 1<<20)
		if err != nil {
			t.Fatalf("PullWasm(gzip=%v): %v", useGzip, err)
		}
		if !bytes.Equal(pullRes.WasmBytes, wasmBytes) {
			t.Fatalf("pulled wasm bytes mismatch (gzip=%v)", useGzip)
		}
		if pullRes.Annotations[oci.AnnotationWasmFnName] != "add-label" {
			t.Errorf("fn name annotation = %q, want add-label", pullRes.Annotations[oci.AnnotationWasmFnName])
		}
		if pullRes.Annotations[oci.AnnotationWasmFnABI] != oci.WasmABIVersionV1 {
			t.Errorf("abi annotation = %q, want %s", pullRes.Annotations[oci.AnnotationWasmFnABI], oci.WasmABIVersionV1)
		}
	}

	// Reject non-WASM payload on push.
	if _, err := client.PushWasm(context.Background(), []byte("not-wasm"), u.Host+"/acme/bad:v1", oci.PushWasmOptions{}); !errors.Is(err, oci.ErrInvalidWasmMagic) {
		t.Fatalf("expected ErrInvalidWasmMagic, got: %v", err)
	}
}
