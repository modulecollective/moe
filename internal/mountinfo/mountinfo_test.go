package mountinfo

import "testing"

func TestBelow(t *testing.T) {
	for _, tc := range []struct {
		name, root, point string
		want              bool
	}{
		{"nested", "/tmp/x", "/tmp/x/deps", true},
		{"root", "/tmp/x", "/tmp/x", true},
		{"sibling", "/tmp/x", "/tmp/x-next", false},
		{"ancestor", "/tmp/x", "/tmp", false},
		{"escaped", "/tmp/a b", `/tmp/a\040b/deps`, true},
	} {
		got, err := Below(tc.root, "1 2 3:4 / / rw - tmpfs tmpfs rw\n3 1 3:4 /o "+tc.point+" rw - tmpfs tmpfs rw\n")
		if err != nil || got != tc.want {
			t.Errorf("%s: got %v %v", tc.name, got, err)
		}
	}
	if _, err := Below("/tmp/x", "bad\n"); err == nil {
		t.Error("malformed table accepted")
	}
}
