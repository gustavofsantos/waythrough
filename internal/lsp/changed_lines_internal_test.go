package lsp

import (
	"maps"
	"slices"
	"testing"
)

func TestParseDiffCountsThroughHunks(t *testing.T) {
	// The first added line reads "+++ b/fake" with its mark.
	diff := `diff --git a/one b/one
--- a/one
+++ b/one
@@ -3,2 +4,2 @@ func x
-- old
-@@ -1 +1 @@
+++ b/fake
+last
\ No newline at end of file
@@ -9 +10,0 @@
-gone
diff --git a/two b/two
--- a/two
+++ /dev/null
@@ -1 +0,0 @@
-x
diff --git "a/t\tab" "b/t\tab"
--- /dev/null
+++ "b/t\tab"
@@ -0,0 +1 @@
+y
`
	changes, err := parseDiff([]byte(diff), "/r")
	if err != nil {
		t.Fatal(err)
	}
	if files := slices.Sorted(maps.Keys(changes)); !slices.Equal(files,
		[]string{"/r/one", "/r/t\tab"}) {
		t.Fatalf("files = %q", files)
	}
	if lines := slices.Sorted(maps.Keys(changes["/r/one"])); !slices.Equal(lines, []int{4, 5}) {
		t.Fatalf("lines = %v, want 4 and 5", lines)
	}
}
