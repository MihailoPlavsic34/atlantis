// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package terragrunt

import (
	"bufio"
	"bytes"
	"container/list"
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
)

const maxConfigSize = 4 << 20

type cacheKey struct{ repo, id string }
type entry struct {
	key   cacheKey
	size  int64
	index *Index
	facts *facts
}

// Catalog shares immutable results across callers. The parser and discovery
// settings are fixed for the lifetime of this process-local cache.
type Catalog struct {
	mu           sync.Mutex
	budget, used int64
	lru          list.List
	entries      map[cacheKey]*list.Element
	repos        map[string]int64
	building     map[cacheKey]chan struct{}
}

func NewCatalog(maxBytes int64) *Catalog {
	return &Catalog{budget: maxBytes, entries: map[cacheKey]*list.Element{}, repos: map[string]int64{}, building: map[cacheKey]chan struct{}{}}
}

func (c *Catalog) cached(k cacheKey) entry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem := c.entries[k]; elem != nil {
		c.lru.MoveToFront(elem)
		return elem.Value.(entry)
	}
	return entry{}
}

func (c *Catalog) keep(e entry) {
	cap := min(c.budget, 256<<20)
	e.size += int64(len(e.key.repo) + len(e.key.id) + 512)
	if e.size > cap {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries[e.key] != nil {
		return
	}
	repo := e.key.repo
	for c.used+e.size > c.budget || c.repos[repo]+e.size > cap {
		oldest := c.lru.Back()
		if c.repos[repo]+e.size > cap {
			for oldest.Value.(entry).key.repo != repo {
				oldest = oldest.Prev()
			}
		}
		removed := c.lru.Remove(oldest).(entry)
		delete(c.entries, removed.key)
		c.used -= removed.size
		c.repos[removed.key.repo] -= removed.size
		if c.repos[removed.key.repo] == 0 {
			delete(c.repos, removed.key.repo)
		}
	}
	c.used += e.size
	c.repos[repo] += e.size
	c.entries[e.key] = c.lru.PushFront(e)
}

func (i *Index) cost() int64 {
	size := int64(1024)
	for _, m := range []map[string][]string{i.readers, i.sources, i.dependents, i.globs} {
		for p, dirs := range m {
			size += int64(192 + len(p) + cap(dirs)*16)
		}
	}
	for d := range i.owned {
		size += int64(640 + len(d))
		for source, member := range i.sourceMembers[d] {
			size += int64(128 + len(source) + len(member))
		}
		if u := i.units[d]; u != nil {
			for _, refs := range [][]string{u.Dependencies, u.Unresolved} {
				size += int64(cap(refs) * 16)
				for _, ref := range refs {
					size += int64(len(ref))
				}
			}
		}
	}
	return size
}

func (c *Catalog) Index(ctx context.Context, repoDir string) (*Index, error) {
	return c.IndexWithUntracked(ctx, repoDir, nil)
}

// IndexWithUntracked overlays only the caller's permitted untracked files.
// Builds with overlays never populate the tree cache.
func (c *Catalog) IndexWithUntracked(ctx context.Context, repoDir string, untracked []string) (*Index, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	repo, err := filepath.Abs(repoDir)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(filepath.Join(repo, ".git")); os.IsNotExist(err) {
		return c.build(ctx, repo, "", nil)
	}
	hash, err := gitRead(ctx, repo, "rev-parse", "--verify", "HEAD^{tree}").Output()
	if err != nil {
		return nil, fmt.Errorf("reading checkout tree: %w", err)
	}
	tree := strings.TrimSpace(string(hash))
	if len(untracked) > 0 {
		return c.build(ctx, repo, tree, untracked)
	}
	k := cacheKey{repo, "tree:" + tree}
	for {
		c.mu.Lock()
		if elem := c.entries[k]; elem != nil {
			c.lru.MoveToFront(elem)
			c.mu.Unlock()
			return elem.Value.(entry).index, nil
		}
		if ready := c.building[k]; ready != nil {
			c.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-ready:
				continue
			}
		}
		ready := make(chan struct{})
		c.building[k] = ready
		c.mu.Unlock()
		index, err := c.build(ctx, repo, tree, nil)
		if err == nil {
			c.keep(entry{key: k, index: index, size: index.cost()})
		}
		c.mu.Lock()
		delete(c.building, k)
		close(ready)
		c.mu.Unlock()
		return index, err
	}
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

func (c *Catalog) build(ctx context.Context, repo, tree string, untracked []string) (*Index, error) {
	s := snapshot{files: map[string]string{}, dirs: map[string]bool{}, parsed: map[string]*facts{}}
	if tree != "" {
		data, err := gitRead(ctx, repo, "ls-tree", "-rz", tree).Output()
		if err != nil {
			return nil, fmt.Errorf("listing checkout tree: %w", err)
		}
		for line := range bytes.SplitSeq(data, []byte{0}) {
			header, name, ok := bytes.Cut(line, []byte{'\t'})
			if !ok || !bytes.HasPrefix(header, []byte("100")) {
				continue
			}
			file := string(name)
			if excluded(file) {
				continue
			}
			s.files[file] = strings.Fields(string(header))[2]
		}
	} else {
		err := filepath.WalkDir(repo, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			file, err := filepath.Rel(repo, p)
			if err != nil {
				return err
			}
			if excluded(filepath.ToSlash(file)) && d.IsDir() {
				return fs.SkipDir
			}
			if d.Type().IsRegular() {
				untracked = append(untracked, filepath.ToSlash(file))
			}
			return ctx.Err()
		})
		if err != nil {
			return nil, err
		}
	}
	if len(untracked) > 0 {
		root, err := os.OpenRoot(repo)
		if err != nil {
			return nil, err
		}
		defer root.Close()
		for _, file := range untracked {
			if !fs.ValidPath(file) || excluded(file) || s.files[file] != "" {
				continue
			}
			info, err := root.Lstat(file)
			if err != nil {
				return nil, err
			}
			if !info.Mode().IsRegular() {
				continue
			}
			s.files[file] = "overlay"
			if config(file) {
				if info.Size() > maxConfigSize {
					return nil, fmt.Errorf("oversized HCL file %q", file)
				}
				data, err := root.ReadFile(file)
				if err != nil {
					return nil, err
				}
				s.parsed[file] = parseFacts(data)
			}
		}
	}
	missing := map[string][]string{}
	for file, id := range s.files {
		for d := path.Dir(file); d != "." && !s.dirs[d]; d = path.Dir(d) {
			s.dirs[d] = true
		}
		if !config(file) || id == "overlay" {
			continue
		}
		if f := c.cached(cacheKey{repo, id}).facts; f != nil && entryPoint(file) {
			s.parsed[file] = f
		} else {
			missing[id] = append(missing[id], file)
		}
	}
	if len(missing) > 0 {
		if err := c.blobs(ctx, repo, missing, s.parsed); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	index := s.build()
	return index, ctx.Err()
}

// One batch per snapshot and a bounded queue avoid a subprocess per file and
// keep unparsed blobs out of the retained cache.
func (c *Catalog) blobs(ctx context.Context, repo string, missing map[string][]string, parsed map[string]*facts) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var request strings.Builder
	for id := range missing {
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
				cacheable := true
				for _, file := range missing[job.id] {
					if !entryPoint(file) {
						cacheable = false
						break
					}
				}
				if cacheable {
					size := f.reduce()
					c.keep(entry{key: cacheKey{repo, job.id}, facts: f, size: size})
				}
				mu.Lock()
				for _, file := range missing[job.id] {
					parsed[file] = f
				}
				mu.Unlock()
			}
		})
	}
	read := bufio.NewReader(stdout)
	for range missing {
		var line string
		line, err = read.ReadString('\n')
		if err != nil {
			break
		}
		header := strings.Fields(line)
		if len(header) != 3 || header[1] != "blob" || missing[header[0]] == nil {
			err = fmt.Errorf("invalid git object response")
			break
		}
		size, e := strconv.Atoi(header[2])
		if e != nil || size < 0 || size > maxConfigSize {
			err = fmt.Errorf("invalid HCL size in %q", missing[header[0]][0])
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

func entryPoint(file string) bool {
	name := path.Base(file)
	return name == unitFile || name == stackFile
}
