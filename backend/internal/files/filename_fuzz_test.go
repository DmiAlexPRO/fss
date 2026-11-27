package files

import (
	"bytes"
	"mime/multipart"
	"testing"
)

func FuzzMultipartFilenameRoundTrip(f *testing.F) {
	for _, seed := range []string{
		"notes.txt",
		"отчёт.txt",
		"%0A.txt",
		`semi;colon.txt`,
		`quote".txt`,
		"name*=value.txt",
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, name string) {
		if ValidateFilename(name, 255) != nil {
			t.Skip()
		}

		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		if _, err := writer.CreateFormFile("files", name); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}

		part, err := multipart.NewReader(&body, writer.Boundary()).NextRawPart()
		if err != nil {
			t.Fatal("valid filename generated invalid multipart")
		}
		decoded, ok := multipartFilename(part.Header.Values("Content-Disposition"))
		if !ok || decoded != name {
			t.Fatal("valid filename did not round trip")
		}
	})
}
