package indexer

import (
	"context"
	"fmt"
	"hash/fnv"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/mod/modfile"

	"github.com/walkindude/gosymdb/store"
)

// gitWorktree describes how the working tree containing a module differs from
// the commit the index was built at.
type gitWorktree struct {
	// root is the repository's top-level directory, symlinks resolved.
	root string
	// changed holds repo-relative, slash-separated paths that differ from the
	// indexed commit: committed since, modified but uncommitted, or untracked.
	// An untracked directory appears once, with a trailing slash.
	changed []string
}

// loadGitWorktree returns ok=false when git cannot answer (no indexed commit,
// not a repository, commit no longer reachable); the caller then hashes files.
func loadGitWorktree(indexedCommit, dir string) (gitWorktree, bool) {
	if indexedCommit == "" {
		return gitWorktree{}, false
	}
	root, err := gitOutput(dir, "rev-parse", "--show-toplevel")
	if err != nil || len(root) == 0 {
		return gitWorktree{}, false
	}
	// No "..HEAD": comparing the commit against the working tree is what picks
	// up edits that have not been committed yet.
	tracked, err := gitOutput(root[0], "diff", "--name-only", indexedCommit)
	if err != nil {
		return gitWorktree{}, false
	}
	untracked, err := gitOutput(root[0], "ls-files", "--others", "--exclude-standard", "--directory")
	if err != nil {
		return gitWorktree{}, false
	}
	return gitWorktree{root: root[0], changed: append(tracked, untracked...)}, true
}

// gitOutput runs git in dir and returns its non-empty output lines.
func gitOutput(dir string, args ...string) ([]string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	var lines []string
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return lines, nil
}

// provesUnchanged reports whether git can vouch that nothing in pkg's
// directory differs from the indexed commit. False means "ask the file
// hashes", not "stale": a changed file may already have been re-indexed.
func (w gitWorktree) provesUnchanged(pkg store.PackageMetaRow) bool {
	pkgDir, err := packageDir(pkg.ModuleRoot, pkg.PackagePath)
	if err != nil {
		return false
	}
	// git reports its root with symlinks resolved, so resolve ours to match;
	// otherwise a module under a symlinked path never lines up with the diff.
	if resolved, err := filepath.EvalSymlinks(pkgDir); err == nil {
		pkgDir = resolved
	}
	rel, err := filepath.Rel(w.root, pkgDir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false // outside this repository: git knows nothing about it
	}
	relDir := filepath.ToSlash(rel) + "/"
	if rel == "." {
		relDir = ""
	}
	for _, f := range w.changed {
		inPkgDir := strings.HasPrefix(f, relDir)
		untrackedParentDir := strings.HasSuffix(f, "/") && strings.HasPrefix(relDir, f)
		if inPkgDir || untrackedParentDir {
			return false
		}
	}
	return true
}

// packageDir resolves the filesystem directory for a Go package, given
// the module root directory and the package's import path.
func packageDir(moduleRoot, packagePath string) (string, error) {
	modFilePath := filepath.Join(moduleRoot, "go.mod")
	data, err := os.ReadFile(modFilePath)
	if err != nil {
		return "", err
	}
	modFile, err := modfile.Parse(modFilePath, data, nil)
	if err != nil {
		return "", fmt.Errorf("parse go.mod: %w", err)
	}
	if modFile.Module == nil {
		return "", fmt.Errorf("no module directive in go.mod")
	}
	modPath := modFile.Module.Mod.Path

	if packagePath == modPath {
		return moduleRoot, nil
	}
	if !strings.HasPrefix(packagePath, modPath+"/") {
		return "", fmt.Errorf("package %s is not under module %s", packagePath, modPath)
	}
	suffix := strings.TrimPrefix(packagePath, modPath+"/")
	return filepath.Join(moduleRoot, filepath.FromSlash(suffix)), nil
}

// listGoFiles returns sorted absolute paths of .go files in dir.
func listGoFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if strings.HasSuffix(e.Name(), ".go") {
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	sort.Strings(files)
	return files, nil
}

// ComputeFilesHash computes a deterministic package-level hash by XOR-combining
// the FNV-64a hashes of all files in the sorted list.
// Exported so the indexer can store the hash at index time.
func ComputeFilesHash(files []string) (string, error) {
	var combined uint64
	for _, f := range files {
		fh, err := hashFileUint64(f)
		if err != nil {
			return "", err
		}
		combined ^= fh
	}
	return fmt.Sprintf("%016x", combined), nil
}

// hashFileUint64 returns the FNV-64a hash of a file's contents as a uint64.
func hashFileUint64(path string) (uint64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	h := fnv.New64a()
	h.Write(data)
	return h.Sum64(), nil
}

// hashFile returns the hex-encoded FNV-64a hash of a file's contents.
func hashFile(path string) (string, error) {
	v, err := hashFileUint64(path)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%016x", v), nil
}

// StalePackagesStore returns the packages whose source no longer matches the
// index. File hashes are the authority. Git is consulted first, once for the
// whole index, only to skip hashing packages it can prove are untouched since
// the indexed commit, which keeps the check cheap on very large repositories.
func StalePackagesStore(rs store.ReadStore) ([]string, error) {
	ctx := context.Background()
	pkgs, err := rs.AllPackagePaths(ctx)
	if err != nil {
		return nil, fmt.Errorf("StalePackagesStore: %w", err)
	}
	if len(pkgs) == 0 {
		return nil, nil
	}
	indexedCommit, _ := rs.IndexedCommit(ctx)
	worktree, gitUsable := loadGitWorktree(indexedCommit, pkgs[0].ModuleRoot)

	var stale []string
	for _, pkg := range pkgs {
		if gitUsable && worktree.provesUnchanged(pkg) {
			continue
		}
		isStale, err := fileHashFallbackStore(rs, pkg.ModuleRoot, pkg.PackagePath)
		if err != nil || isStale {
			stale = append(stale, pkg.PackagePath)
		}
	}
	return stale, nil
}

// hasNewProductionFiles returns true when the package directory contains a
// non-test .go file not present in the indexed file list. Resolution failures
// are treated as stale (conservative).
func hasNewProductionFiles(moduleRoot, packagePath string, indexed map[string]bool) bool {
	pkgDir, err := packageDir(moduleRoot, packagePath)
	if err != nil {
		return true
	}
	diskFiles, err := listGoFiles(pkgDir)
	if err != nil {
		return true
	}
	for _, df := range diskFiles {
		base := filepath.Base(df)
		if !indexed[base] && !strings.HasSuffix(base, "_test.go") {
			return true
		}
	}
	return false
}

// fileHashFallbackStore is the store.ReadStore-backed equivalent of fileHashFallback.
func fileHashFallbackStore(rs store.ReadStore, moduleRoot, packagePath string) (bool, error) {
	ctx := context.Background()
	files, err := rs.PackageFiles(ctx, moduleRoot, packagePath)
	if err != nil {
		return true, fmt.Errorf("fileHashFallbackStore PackageFiles: %w", err)
	}
	// No early "stale" for a package with no tracked files: a package made
	// only of _test.go files legitimately has none when tests are not
	// indexed. It turns stale when a non-test file appears, like any other.
	if hasNewProductionFiles(moduleRoot, packagePath, packageFileSetByBase(files)) {
		return true, nil
	}
	if len(files) == 0 {
		return false, nil
	}
	stale, complete := comparePerFileHashesStore(files)
	if stale {
		return true, nil
	}
	if complete {
		return false, nil
	}
	return comparePackageHashFromStore(rs, ctx, moduleRoot, packagePath, files)
}

func packageFileSetByBase(files []store.PackageFile) map[string]bool {
	s := make(map[string]bool, len(files))
	for _, f := range files {
		s[filepath.Base(f.FilePath)] = true
	}
	return s
}

func comparePerFileHashesStore(files []store.PackageFile) (stale, complete bool) {
	for _, f := range files {
		if f.FileHash == "" {
			return false, false
		}
		currentHash, err := hashFile(f.FilePath)
		if err != nil || currentHash != f.FileHash {
			return true, true
		}
	}
	return false, true
}

func comparePackageHashFromStore(rs store.ReadStore, ctx context.Context, moduleRoot, packagePath string, files []store.PackageFile) (bool, error) {
	storedHash, err := rs.StoredFilesHash(ctx, moduleRoot, packagePath)
	if err != nil || storedHash == "" {
		return true, nil
	}
	paths := make([]string, 0, len(files))
	for _, f := range files {
		paths = append(paths, f.FilePath)
	}
	sort.Strings(paths)
	currentHash, err := ComputeFilesHash(paths)
	if err != nil {
		return true, nil
	}
	return currentHash != storedHash, nil
}
