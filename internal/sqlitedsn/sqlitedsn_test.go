package sqlitedsn

import "testing"

func TestFile(t *testing.T) {
	cases := map[string]string{
		"/var/lib/webcode/state.db":        "file:///var/lib/webcode/state.db?_txlock=immediate",
		"C:/webcode/state/state.db":        "file:///C:/webcode/state/state.db?_txlock=immediate",
		"C:/webcode/project space 测试/s.db": "file:///C:/webcode/project%20space%20%E6%B5%8B%E8%AF%95/s.db?_txlock=immediate",
	}
	for in, want := range cases {
		if got := File(in, "_txlock=immediate"); got != want {
			t.Errorf("File(%q) = %q, want %q", in, got, want)
		}
	}
	if got := File("/a/b.db", ""); got != "file:///a/b.db" {
		t.Errorf("empty query: got %q", got)
	}
}
