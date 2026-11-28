package files

import "testing"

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
