package compressutil

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func TestRoundTrip(t *testing.T) {
	in := []byte(strings.Repeat("payload that compresses well. ", 200))
	zs, err := Compress(in)
	if err != nil {
		t.Fatalf("Compress: %v", err)
	}
	if len(zs) >= len(in) {
		t.Errorf("did not shrink: in=%d zs=%d", len(in), len(zs))
	}
	if !HasMagic(zs) {
		t.Errorf("compressed output missing magic bytes: %x", zs[:min(4, len(zs))])
	}
	out, err := MaybeDecompress(zs, 1<<20)
	if err != nil {
		t.Fatalf("MaybeDecompress: %v", err)
	}
	if !bytes.Equal(out, in) {
		t.Errorf("round-trip mismatch (in=%d out=%d)", len(in), len(out))
	}
}

// Verifies the legacy-passthrough contract: a plaintext payload (the shape of
// every pre-compression object in S3) round-trips through MaybeDecompress
// unchanged. This is what lets us deploy compression without a migration.
func TestPassthrough(t *testing.T) {
	for _, in := range [][]byte{
		[]byte(`{"slug":"x"}`),
		[]byte(`<!doctype html><html></html>`),
		[]byte(`.foo { color: red; }`),
		nil,
		{},
		{0x28}, // single byte of the magic — too short to be valid, must pass through
	} {
		out, err := MaybeDecompress(in, 1<<20)
		if err != nil {
			t.Errorf("MaybeDecompress(%q): %v", in, err)
			continue
		}
		if !bytes.Equal(out, in) {
			t.Errorf("passthrough mismatch: %q vs %q", out, in)
		}
	}
}

// TestMaybeDecompressCap is the decompression-bomb guard: every frame shape an
// attacker can plant must stop at the cap, not after materialising the payload.
func TestMaybeDecompressCap(t *testing.T) {
	const capBytes = 1 << 20
	big := make([]byte, capBytes+1)

	declared, err := Compress(big)
	if err != nil {
		t.Fatalf("Compress: %v", err)
	}

	var streamed bytes.Buffer
	enc, err := zstd.NewWriter(&streamed)
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	_, _ = enc.Write(big)
	_ = enc.Close()

	half, err := Compress(big[:capBytes/2+1])
	if err != nil {
		t.Fatalf("Compress: %v", err)
	}
	concatenated := append(append([]byte{}, half...), half...)

	for name, in := range map[string][]byte{
		"declared size":       declared,
		"streamed, no size":   streamed.Bytes(),
		"concatenated frames": concatenated,
	} {
		out, err := MaybeDecompress(in, capBytes)
		if !errors.Is(err, ErrTooLarge) && err == nil {
			t.Errorf("%s: decoded %d bytes past a %d cap", name, len(out), capBytes)
		}
	}

	ok, err := MaybeDecompress(declared, capBytes+1)
	if err != nil || len(ok) != capBytes+1 {
		t.Errorf("payload exactly at the cap: len=%d err=%v", len(ok), err)
	}
}
