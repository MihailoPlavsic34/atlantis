// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package terragrunt

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"

	lru "github.com/hashicorp/golang-lru/v2"
	"golang.org/x/sync/singleflight"
)

const maxConfigSize = 4 << 20

// Indexing 13,000 units takes about two seconds. Keeping a few recent trees
// lets plan, policy check and apply share one index per commit.
const cachedTrees = 8

// Catalog shares immutable indexes across callers. Git tree IDs are content
// addressed, so clones of the same commit for different pull requests share one.
type Catalog struct {
	indexes *lru.Cache[string, *Index]
	builds  singleflight.Group
}

func NewCatalog() *Catalog {
	indexes, err := lru.New[string, *Index](cachedTrees)
	if err != nil {
		panic(err) // Only a non-positive constant size can fail.
	}
	return &Catalog{indexes: indexes}
}

// Index describes the tree at HEAD, not the files on disk.
func (c *Catalog) Index(ctx context.Context, repo string) (*Index, error) {
	tree, err := headTree(ctx, repo)
	if err != nil {
		return nil, err
	}
	if index, ok := c.indexes.Get(tree); ok {
		return index, nil
	}
	built, err, _ := c.builds.Do(tree, func() (any, error) {
		index, err := build(ctx, repo, tree, nil)
		if err == nil {
			c.indexes.Add(tree, index)
		}
		return index, err
	})
	if err != nil {
		return nil, err
	}
	return built.(*Index), nil
}

// IndexWithUntracked overlays only the caller's permitted untracked files.
// It never populates the cache.
func (c *Catalog) IndexWithUntracked(ctx context.Context, repo string, untracked []string) (*Index, error) {
	if len(untracked) == 0 {
		return c.Index(ctx, repo)
	}
	tree, err := headTree(ctx, repo)
	if err != nil {
		return nil, err
	}
	return build(ctx, repo, tree, untracked)
}

func headTree(ctx context.Context, repo string) (string, error) {
	hash, err := gitRead(ctx, repo, "rev-parse", "--verify", "HEAD^{tree}").Output()
	if err != nil {
		return "", fmt.Errorf("reading checkout tree: %w", err)
	}
	return strings.TrimSpace(string(hash)), nil
}

// BaseFile reads a config at the target of an Atlantis merge checkout. A
// missing ref is an error. Only an absent path in a known tree counts as new.
func BaseFile(ctx context.Context, repo, branch, name string) (bool, []byte, error) {
	if !filepath.IsLocal(name) || branch == "" {
		return false, nil, fmt.Errorf("invalid base file or branch")
	}
	ref := "refs/remotes/origin/" + branch
	out, err := gitRead(ctx, repo, "--literal-pathspecs", "ls-tree", "-z", ref, "--", name).Output()
	if err != nil {
		return false, nil, fmt.Errorf("reading Git target %q: %w", branch, err)
	}
	if len(out) == 0 {
		return false, nil, nil
	}
	header, path, ok := strings.Cut(strings.TrimSuffix(string(out), "\x00"), "\t")
	fields := strings.Fields(header)
	if !ok || path != name || len(fields) != 3 || fields[1] != "blob" || fields[0] == "120000" {
		return false, nil, fmt.Errorf("invalid base config %q", name)
	}
	if filepath.Base(name) == "terragrunt.hcl" {
		return true, nil, nil
	}
	data, err := gitRead(ctx, repo, "cat-file", "blob", fields[2]).Output()
	if err != nil || len(data) > maxConfigSize {
		return false, nil, fmt.Errorf("cannot read base config %q", name)
	}
	return true, data, nil
}

func gitRead(ctx context.Context, repo string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = repo
	cmd.Env = append(cmd.Environ(), "GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1")
	return cmd
}

func excluded(file string) bool {
	for part := range strings.SplitSeq(file, "/") {
		switch part {
		case ".git", ".terragrunt-cache", ".terragrunt-stack", ".terragrunt", ".terraform", "vendor", "node_modules":
			return true
		}
	}
	return false
}

func config(file string) bool {
	return strings.HasSuffix(file, ".hcl") && path.Base(file) != ".terraform.lock.hcl"
}

func build(ctx context.Context, repo, tree string, untracked []string) (*Index, error) {
	s := &snapshot{files: map[string]bool{}, dirs: map[string]bool{}, parsed: map[string]*facts{}}
	data, err := gitRead(ctx, repo, "ls-tree", "-rz", tree).Output()
	if err != nil {
		return nil, fmt.Errorf("listing checkout tree: %w", err)
	}
	blobs := map[string][]string{} // blob ID to the configurations that contain it
	for line := range bytes.SplitSeq(data, []byte{0}) {
		header, name, ok := bytes.Cut(line, []byte{'\t'})
		file := string(name)
		if !ok || !bytes.HasPrefix(header, []byte("100")) || excluded(file) {
			continue
		}
		s.files[file] = true
		if config(file) {
			id := strings.Fields(string(header))[2]
			blobs[id] = append(blobs[id], file)
		}
	}
	if err := s.overlay(repo, untracked); err != nil {
		return nil, err
	}
	for file := range s.files {
		for d := path.Dir(file); d != "." && !s.dirs[d]; d = path.Dir(d) {
			s.dirs[d] = true
		}
	}
	if err := readBlobs(ctx, repo, blobs, s.parsed); err != nil {
		return nil, err
	}
	return s.build(), ctx.Err()
}

func (s *snapshot) overlay(repo string, untracked []string) error {
	if len(untracked) == 0 {
		return nil
	}
	root, err := os.OpenRoot(repo)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, file := range untracked {
		if !fs.ValidPath(file) || excluded(file) || s.files[file] {
			continue
		}
		info, err := root.Lstat(file)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		s.files[file] = true
		if config(file) {
			if s.parsed[file], err = readFacts(root, file); err != nil {
				return err
			}
		}
	}
	return nil
}

// readFacts parses one regular configuration file from disk.
func readFacts(root *os.Root, file string) (*facts, error) {
	info, err := root.Lstat(file)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxConfigSize {
		return nil, fmt.Errorf("expected a regular HCL file under %d bytes at %q", maxConfigSize, file)
	}
	data, err := root.ReadFile(file)
	if err != nil {
		return nil, err
	}
	return parseFacts(data), nil
}

// readBlobs parses every blob with one git process and a few parsers.
func readBlobs(ctx context.Context, repo string, blobs map[string][]string, parsed map[string]*facts) error {
	if len(blobs) == 0 {
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var request strings.Builder
	for id := range blobs {
		request.WriteString(id + "\n")
	}
	cmd := gitRead(ctx, repo, "cat-file", "--batch")
	cmd.Stdin = strings.NewReader(request.String())
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	type blob struct {
		id   string
		data []byte
	}
	jobs := make(chan blob, 8)
	var wg sync.WaitGroup
	var mu sync.Mutex
	for range min(runtime.GOMAXPROCS(0), 6) {
		wg.Go(func() {
			for job := range jobs {
				if ctx.Err() != nil {
					continue
				}
				f := parseFacts(job.data)
				mu.Lock()
				for _, file := range blobs[job.id] {
					parsed[file] = f
				}
				mu.Unlock()
			}
		})
	}
	read := bufio.NewReader(stdout)
	for range blobs {
		var line string
		line, err = read.ReadString('\n')
		if err != nil {
			break
		}
		header := strings.Fields(line)
		if len(header) != 3 || header[1] != "blob" || blobs[header[0]] == nil {
			err = fmt.Errorf("invalid git object response")
			break
		}
		size, e := strconv.Atoi(header[2])
		if e != nil || size < 0 || size > maxConfigSize {
			err = fmt.Errorf("invalid HCL size in %q", blobs[header[0]][0])
			break
		}
		buf := make([]byte, size+1)
		if _, err = io.ReadFull(read, buf); err != nil {
			break
		}
		jobs <- blob{header[0], buf[:size]}
	}
	close(jobs)
	if err != nil {
		cancel()
	}
	wait := cmd.Wait()
	wg.Wait()
	if err != nil {
		return fmt.Errorf("reading HCL blobs: %w", err)
	}
	if wait != nil {
		return fmt.Errorf("reading Git objects: %w", wait)
	}
	return nil
}
