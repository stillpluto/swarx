package evidence

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stillpluto/swarx/internal/testutil"
)

func importTestRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.NoError(t, err)
	return root
}

func writeImportFixture(t *testing.T, root, name, contents string) {
	t.Helper()
	path := filepath.Join(root, name)
	testutil.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	testutil.NoError(t, os.WriteFile(path, []byte(contents), 0600))
}

type importRead struct {
	source, text, reason string
}

func collectImport(t *testing.T, root, path string) ([]importRead, error) {
	t.Helper()
	var records []importRead
	err := WalkImport(t.Context(), root, path, func(source, text, skip string) error {
		if skip != "" && text != "" {
			t.Fatal("skipped import exposed file contents")
		}
		if filepath.IsAbs(source) {
			t.Fatal("import exposed an absolute source")
		}
		records = append(records, importRead{source, text, skip})
		return nil
	})
	return records, err
}

func TestWalkImportDirectorySkipsExcludedEntries(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required to test ignore rules")
	}
	root, other := importTestRoot(t), importTestRoot(t)
	writeImportFixture(t, root, ".gitignore", "*.log\n!keep.log\nignored-tree/\n")
	writeImportFixture(t, root, "data/.gitignore", "/local.ignore\n")
	writeImportFixture(t, root, "data/a/report.txt", "first\n")
	writeImportFixture(t, root, "data/b/report.txt", "second\n")
	writeImportFixture(t, root, "data/b/keep.log", "kept\n")
	writeImportFixture(t, root, "data/ignored.log", "ignored")
	writeImportFixture(t, root, "data/local.ignore", "ignored")
	writeImportFixture(t, root, "data/ignored-tree/file.txt", "ignored subtree")
	writeImportFixture(t, root, "data/node_modules/read.txt", "dependency")
	writeImportFixture(t, root, "data/subproject/.git/config", "metadata")
	writeImportFixture(t, root, "data/subproject/read.txt", "another repo")
	writeImportFixture(t, root, "data/.aws/synthetic", "credential")
	writeImportFixture(t, root, "data/.env.local", "excluded file")
	writeImportFixture(t, root, "data/binary.dat", "\x00\xff")
	writeImportFixture(t, other, "outside.txt", "outside")
	testutil.NoError(t, os.Symlink(filepath.Join(other, "outside.txt"), filepath.Join(root, "data", "unsafe-link")))
	testutil.NoError(t, syscall.Mkfifo(filepath.Join(root, "data", "fifo"), 0600))

	got, err := collectImport(t, root, "data")
	testutil.NoError(t, err)
	contents := map[string]string{}
	reasons := map[string]int{}
	for _, line := range got {
		if line.reason == "" {
			contents[line.source] = line.text
		} else {
			reasons[line.reason]++
			if (line.reason == importExcluded || line.reason == "ignored path" || line.reason == "symbolic link skipped") && line.source != "" {
				t.Fatal("skipped private, ignored, or symlink path exposed its source")
			}
		}
	}
	if len(contents) != 4 || contents["data/a/report.txt"] != "first\n" || contents["data/b/report.txt"] != "second\n" || contents["data/b/keep.log"] != "kept\n" {
		t.Fatalf("unexpected directory contents: %#v", contents)
	}
	if reasons["ignored path"] != 3 || reasons[importExcluded] != 4 || reasons["symbolic link skipped"] != 1 ||
		reasons["binary file"] != 1 || reasons[importSpecial] != 1 {
		t.Fatalf("unexpected skip counts: %#v", reasons)
	}
	// An explicit regular file may be ignored by Git.
	got, err = collectImport(t, root, filepath.Join(root, "data", "ignored.log"))
	testutil.NoError(t, err)
	if len(got) != 1 || got[0] != (importRead{"data/ignored.log", "ignored", ""}) {
		t.Fatalf("explicit ignored file was not read: %#v", got)
	}
}

func TestWalkImportConfinesExplicitPaths(t *testing.T) {
	root, other := importTestRoot(t), importTestRoot(t)
	writeImportFixture(t, root, "docs/report.txt", "inside")
	writeImportFixture(t, root, ".ssh/secret-fixture.txt", "excluded")
	writeImportFixture(t, other, "external-fixture.txt", "outside")
	testutil.NoError(t, os.Symlink(filepath.Join(root, "docs", "report.txt"), filepath.Join(root, "inside-link")))
	testutil.NoError(t, os.Symlink(".ssh/secret-fixture.txt", filepath.Join(root, "private-link")))
	testutil.NoError(t, os.Symlink(other, filepath.Join(root, "outside-link")))

	got, err := collectImport(t, root, "inside-link")
	testutil.NoError(t, err)
	if len(got) != 1 || got[0] != (importRead{"docs/report.txt", "inside", ""}) {
		t.Fatalf("unexpected source for project-local symlink: %#v", got)
	}
	got, err = collectImport(t, root, "private-link")
	testutil.NoError(t, err)
	if len(got) != 1 || got[0] != (importRead{"", "", importExcluded}) {
		t.Fatalf("credential symlink exposed its target: %#v", got)
	}
	for _, path := range []string{"docs/../docs/report.txt", "outside-link/external-fixture.txt", filepath.Join(other, "external-fixture.txt")} {
		got, err = collectImport(t, root, path)
		if len(got) != 0 || err == nil || err.Error() != "import path leaves the project" {
			t.Fatalf("unconfined path: %#v, %v", got, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := WalkImport(ctx, root, "docs/report.txt", func(_, _, _ string) error {
		t.Fatal("cancelled import called the visitor")
		return nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
}

func TestWalkImportUsesRepositoryExcludes(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is required to test ignore rules")
	}
	root := importTestRoot(t)
	cmd := exec.CommandContext(t.Context(), git, "init", "--quiet", "--template=", root)
	cmd.Env = []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull}
	testutil.NoError(t, cmd.Run())
	writeImportFixture(t, root, ".git/info/exclude", "/private-local.txt\n")
	writeImportFixture(t, root, "private-local.txt", "unshared")
	writeImportFixture(t, root, ":literal.txt", "shared")
	got, err := collectImport(t, root, ".")
	testutil.NoError(t, err)
	var shared, ignored bool
	for _, read := range got {
		shared = shared || read == (importRead{":literal.txt", "shared", ""})
		ignored = ignored || read == (importRead{"", "", "ignored path"})
		if strings.Contains(read.source, "private-local") || read.text == "unshared" {
			t.Fatal("local repository exclude leaked a source or content")
		}
	}
	if !shared || !ignored {
		t.Fatalf("unexpected results when reading repository excludes: %#v", got)
	}
}

func TestWalkImportBudgets(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required for directory imports")
	}
	root := importTestRoot(t)
	t.Run("file", func(t *testing.T) {
		writeImportFixture(t, root, "exact.txt", strings.Repeat("x", importMaxFile))
		writeImportFixture(t, root, "too-large.txt", strings.Repeat("x", importMaxFile+1))
		got, err := collectImport(t, root, "exact.txt")
		testutil.NoError(t, err)
		if len(got) != 1 || got[0].reason != "" || len(got[0].text) != importMaxFile {
			t.Fatal("file at the byte limit was not retained completely")
		}
		got, err = collectImport(t, root, "too-large.txt")
		testutil.NoError(t, err)
		if len(got) != 1 || got[0].reason != importLarge {
			t.Fatal("oversized file was not rejected")
		}
	})
	t.Run("files", func(t *testing.T) {
		for i := range importMaxFiles + 2 {
			writeImportFixture(t, root, fmt.Sprintf("count/%03d.txt", i), "text")
		}
		got, err := collectImport(t, root, "count")
		testutil.NoError(t, err)
		if len(got) != importMaxFiles+1 || got[importMaxFiles] != (importRead{"", "", importFiles}) {
			t.Fatalf("unexpected file-limit outcome, %d reports", len(got))
		}
	})
	t.Run("total", func(t *testing.T) {
		for i := range importMaxBytes/importMaxFile + 1 {
			writeImportFixture(t, root, fmt.Sprintf("total/%02d.txt", i), strings.Repeat("x", importMaxFile))
		}
		got, err := collectImport(t, root, "total")
		testutil.NoError(t, err)
		var total int
		var budgetReports int
		for _, r := range got {
			total += len(r.text)
			if r.reason == importBudget {
				budgetReports++
			}
		}
		if total != importMaxBytes || budgetReports != 1 {
			t.Fatalf("wanted %d bytes and one budget rejection, got %d bytes and %d rejections", importMaxBytes, total, budgetReports)
		}
	})
}
