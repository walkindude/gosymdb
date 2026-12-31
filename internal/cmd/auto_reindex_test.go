package cmd

import (
	"context"
	"database/sql"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/walkindude/gosymdb/indexer"
	"github.com/walkindude/gosymdb/store/sqlite"
)

const (
	betaPackage     = "example.com/samplemod/beta"
	addedAfterIndex = "AddedAfterIndex"
)

// copySamplemod copies testdata/samplemod into a temp dir so a test can edit
// it, and returns the module root plus a DB path outside the module.
func copySamplemod(t *testing.T) (moduleRoot, dbPath string) {
	t.Helper()
	src, err := filepath.Abs(filepath.Join("..", "..", "testdata", "samplemod"))
	if err != nil {
		t.Fatalf("abs path: %v", err)
	}
	tmp := t.TempDir()
	moduleRoot = filepath.Join(tmp, "samplemod")
	if err := os.CopyFS(moduleRoot, os.DirFS(src)); err != nil {
		t.Fatalf("copy samplemod: %v", err)
	}
	return moduleRoot, filepath.Join(tmp, "symdb.sqlite")
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	base := []string{
		"-c", "user.name=gosymdb-test",
		"-c", "user.email=gosymdb-test@example.com",
		"-c", "commit.gpgsign=false",
	}
	c := exec.Command("git", append(base, args...)...)
	c.Dir = dir
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func commitAll(t *testing.T, dir, message string) {
	t.Helper()
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", message)
}

// copySamplemodAsGitRepo is copySamplemod with the module committed to a
// fresh git repository, so staleness detection takes its git path.
func copySamplemodAsGitRepo(t *testing.T) (moduleRoot, dbPath string) {
	t.Helper()
	moduleRoot, dbPath = copySamplemod(t)
	git(t, moduleRoot, "init", "-q")
	commitAll(t, moduleRoot, "initial")
	return moduleRoot, dbPath
}

func indexForTest(t *testing.T, moduleRoot, dbPath string) {
	t.Helper()
	if err := runIndex(dbPath, moduleRoot, false, false, false, false, false); err != nil {
		t.Fatalf("index: %v", err)
	}
}

// addFuncToBeta drops a new file declaring an exported func into the beta
// package and returns the file's path.
func addFuncToBeta(t *testing.T, moduleRoot string) string {
	t.Helper()
	path := filepath.Join(moduleRoot, "beta", "added_after_index.go")
	src := "package beta\n\nfunc " + addedAfterIndex + "() {}\n"
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

func appendToBetaSource(t *testing.T, moduleRoot string) {
	t.Helper()
	path := filepath.Join(moduleRoot, "beta", "beta.go")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	if _, err := f.WriteString("\nfunc " + addedAfterIndex + "() {}\n"); err != nil {
		t.Fatalf("append %s: %v", path, err)
	}
}

func stalePackages(t *testing.T, dbPath string) []string {
	t.Helper()
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	stale, err := indexer.StalePackagesStore(st)
	if err != nil {
		t.Fatalf("StalePackagesStore: %v", err)
	}
	return stale
}

func symbolIndexed(t *testing.T, dbPath, name string) bool {
	t.Helper()
	db, err := sql.Open(sqlite.DriverName, dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM symbols WHERE name = ?`, name).Scan(&n); err != nil {
		t.Fatalf("count symbols: %v", err)
	}
	return n > 0
}

// runRootCommand executes the real command tree, the way main does, with
// output discarded. Persistent flag state is global, so it is restored after.
// Commands print to os.Stdout directly; cobra's own commands (completion)
// print to the root's writer, which they capture once, so that one is pointed
// at io.Discard rather than at a file this helper closes.
func runRootCommand(t *testing.T, args ...string) error {
	t.Helper()
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open %s: %v", os.DevNull, err)
	}
	oldStdout := os.Stdout
	os.Stdout = devNull
	defer func() {
		os.Stdout = oldStdout
		devNull.Close()
		rootCmd.SetArgs(nil)
		for _, name := range []string{"db", "json", "auto-reindex"} {
			f := rootCmd.PersistentFlags().Lookup(name)
			_ = f.Value.Set(f.DefValue)
			f.Changed = false
		}
	}()
	rootCmd.SetOut(io.Discard)
	rootCmd.SetArgs(args)
	return rootCmd.Execute()
}

func TestStaleness_UncommittedEditInGitRepoIsStale(t *testing.T) {
	moduleRoot, dbPath := copySamplemodAsGitRepo(t)
	indexForTest(t, moduleRoot, dbPath)

	appendToBetaSource(t, moduleRoot)

	if stale := stalePackages(t, dbPath); !slices.Contains(stale, betaPackage) {
		t.Errorf("edited beta.go without committing; stale packages = %v, want %s included", stale, betaPackage)
	}
}

func TestStaleness_UntrackedNewFileInGitRepoIsStale(t *testing.T) {
	moduleRoot, dbPath := copySamplemodAsGitRepo(t)
	indexForTest(t, moduleRoot, dbPath)

	addFuncToBeta(t, moduleRoot)

	if stale := stalePackages(t, dbPath); !slices.Contains(stale, betaPackage) {
		t.Errorf("added an untracked file to beta; stale packages = %v, want %s included", stale, betaPackage)
	}
}

// An index built over uncommitted edits describes those edits, so discarding
// them must make the package stale even though the tree now matches HEAD.
func TestStaleness_DiscardingEditsThatWereIndexedIsStale(t *testing.T) {
	moduleRoot, dbPath := copySamplemodAsGitRepo(t)
	appendToBetaSource(t, moduleRoot)
	indexForTest(t, moduleRoot, dbPath)

	git(t, moduleRoot, "checkout", "--", "beta/beta.go")

	if stale := stalePackages(t, dbPath); !slices.Contains(stale, betaPackage) {
		t.Errorf("discarded indexed edits to beta.go; stale packages = %v, want %s included", stale, betaPackage)
	}
}

func TestAutoReindex_ClearsStalenessAfterCommittedChange(t *testing.T) {
	moduleRoot, dbPath := copySamplemodAsGitRepo(t)
	indexForTest(t, moduleRoot, dbPath)
	addFuncToBeta(t, moduleRoot)
	commitAll(t, moduleRoot, "add func")

	if err := runRootCommand(t, "packages", "--db", dbPath, "--json", "--auto-reindex"); err != nil {
		t.Fatalf("packages --auto-reindex: %v", err)
	}

	if !symbolIndexed(t, dbPath, addedAfterIndex) {
		t.Errorf("%s not indexed after --auto-reindex", addedAfterIndex)
	}
	if stale := stalePackages(t, dbPath); len(stale) != 0 {
		t.Errorf("stale packages after --auto-reindex = %v, want none (every later query would re-index again)", stale)
	}
}

func TestAutoReindex_ClearsStalenessWhileEditsAreUncommitted(t *testing.T) {
	moduleRoot, dbPath := copySamplemodAsGitRepo(t)
	indexForTest(t, moduleRoot, dbPath)
	addFuncToBeta(t, moduleRoot)

	if err := runRootCommand(t, "packages", "--db", dbPath, "--json", "--auto-reindex"); err != nil {
		t.Fatalf("packages --auto-reindex: %v", err)
	}

	if !symbolIndexed(t, dbPath, addedAfterIndex) {
		t.Errorf("%s not indexed after --auto-reindex", addedAfterIndex)
	}
	if stale := stalePackages(t, dbPath); len(stale) != 0 {
		t.Errorf("stale packages after --auto-reindex = %v, want none (every later query would re-index again)", stale)
	}
}

// --auto-reindex is a global flag, so every command that answers from the
// index has to honor it. A command missing from the table fails the test, so
// a new query command cannot ship without being covered here.
func TestAutoReindex_HonoredByEveryQueryCommand(t *testing.T) {
	argsByCommand := map[string][]string{
		"find":         {"--q", "Beta"},
		"def":          {"Use"},
		"callers":      {"--symbol", "example.com/samplemod/beta.Use"},
		"callees":      {"--symbol", "example.com/samplemod/beta.Use"},
		"blast-radius": {"--symbol", "example.com/samplemod/beta.Use"},
		"dead":         {},
		"packages":     {},
		"health":       {},
		"implementors": {"--iface", "Doer"},
		"references":   {"--symbol", "Store"},
	}

	for _, c := range rootCmd.Commands() {
		if !queriesIndex(c) {
			continue
		}
		name := c.Name()
		t.Run(name, func(t *testing.T) {
			args, ok := argsByCommand[name]
			if !ok {
				t.Fatalf("query command %q has no entry in argsByCommand; add one so --auto-reindex is verified for it", name)
			}
			moduleRoot, dbPath := copySamplemod(t)
			indexForTest(t, moduleRoot, dbPath)
			addFuncToBeta(t, moduleRoot)

			full := append([]string{name, "--db", dbPath, "--json", "--auto-reindex"}, args...)
			if err := runRootCommand(t, full...); err != nil {
				t.Fatalf("%v: %v", full, err)
			}

			if !symbolIndexed(t, dbPath, addedAfterIndex) {
				t.Errorf("%s --auto-reindex answered without re-indexing: %s is not in the index", name, addedAfterIndex)
			}
		})
	}
}

// Shell completion and usage logging never read the index, so they must work
// in a directory that has no database (a fresh machine generating completions,
// a usage-logging hook firing in an unindexed repository).
func TestCommandsThatNeverReadTheIndexRunWithoutDatabase(t *testing.T) {
	for _, args := range [][]string{
		{"completion", "zsh"},
		{"log-tool-use", "--tool", "rg"},
	} {
		t.Run(args[0], func(t *testing.T) {
			t.Chdir(t.TempDir())
			if err := runRootCommand(t, args...); err != nil {
				t.Errorf("%v in a directory with no database: %v", args, err)
			}
		})
	}
}
