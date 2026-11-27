package files

import (
	"fmt"
	"strings"
	"testing"
)

func TestUploadFilenameEncoding(t *testing.T) {
	encodedBoundary := strings.Repeat("%D1%8F", 127) + "x"
	for _, tc := range []struct {
		wire, want string
		encoded    bool
	}{
		{"a%22b", `a"b`, true},
		{"a%2522b", "a%22b", true},
		{"a%22b", "a%22b", false},
		{encodedBoundary, strings.Repeat("я", 127) + "x", true},
		{encodedBoundary + "x", "", true},
		{"%2e%2e", "", true},
		{"a%2Fb", "", true},
		{"a%5Cb", "", true},
		{"a%0Ab", "", true},
		{"%FF", "", true},
		{"a%2", "", true},
	} {
		header := fmt.Sprintf(`form-data; name="files"; filename="%s"`, tc.wire)
		name, err := uploadFilename([]string{header}, tc.encoded, 255)
		if tc.want == "" && err == nil || tc.want != "" && (err != nil || name != tc.want) {
			t.Errorf("filename %q (encoded=%t) returned %q, %v", tc.wire, tc.encoded, name, err)
		}
	}
}

func TestMultipartOriginalFilename(t *testing.T) {
	for _, header := range []string{
		`form-data; name="files"; filename="../bad.txt"; filename*=UTF-8''okay.txt`,
		`form-data; name="files"; filename*0="okay"; filename*1=".txt"`,
		`form-data; name*=UTF-8''files; filename="okay.txt"`,
	} {
		if _, ok := multipartFilename([]string{header}); ok {
			t.Fatalf("accepted ambiguous disposition: %s", header)
		}
	}

	if name, ok := multipartFilename([]string{
		`form-data; name="files"; filename="a;filename*=b.txt"`,
	}); !ok || name != "a;filename*=b.txt" {
		t.Fatal("rejected valid quoted filename")
	}
	if _, ok := multipartFilename([]string{
		`form-data; name="files"; filename="one.txt"`,
		`form-data; name="files"; filename="two.txt"`,
	}); ok {
		t.Fatal("accepted duplicate header")
	}
}

func TestFilename(t *testing.T) {
	for _, name := range []string{"", ".", "..", "../a.txt", "a\\b.txt", "bad\x00.txt", string([]byte{255})} {
		if ValidateFilename(name, 255) == nil {
			t.Errorf("accepted %q", name)
		}
	}
	if e := ValidateFilename("отчёт.txt", 255); e != nil {
		t.Fatal(e)
	}
}
