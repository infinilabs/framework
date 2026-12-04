package main

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
)

func TestSegmentWrapsBase64WithoutChangingContent(t *testing.T) {
	input := bytes.Repeat([]byte("VFS static asset payload "), 4096)
	got := segment(bytes.NewBuffer(input))

	if !strings.HasPrefix(got, "`\n") || !strings.HasSuffix(got, "`") {
		t.Fatalf("segment has invalid raw string delimiters")
	}
	encodedLines := strings.Split(strings.TrimSuffix(strings.TrimPrefix(got, "`\n"), "\n`"), "\n")
	var encoded strings.Builder
	for i, line := range encodedLines {
		if len(line) == 0 {
			t.Fatalf("unexpected empty base64 line at index %d", i)
		}
		if len(line) > 80 {
			t.Fatalf("base64 line %d is %d characters; want at most 80", i, len(line))
		}
		encoded.WriteString(line)
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded.String())
	if err != nil {
		t.Fatalf("decode generated base64: %v", err)
	}
	if !bytes.Equal(decoded, input) {
		t.Fatalf("decoded content differs: got %d bytes, want %d", len(decoded), len(input))
	}
}
