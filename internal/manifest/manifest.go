// Package manifest reads declarative instance definitions: YAML files, optionally several
// documents separated by "---", each describing one VM or microVM. The fields are those of
// instance.Spec (what `bunk export` prints), plus an optional desired state.
package manifest

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/htcosta/bunk/internal/instance"
)

// Desired states of an instance.
const (
	StateRunning = "running"
	StateStopped = "stopped"
)

// Resource is one document of a manifest.
type Resource struct {
	Spec   instance.Spec
	State  string // "": start a new instance, leave an existing one as it is; or StateRunning / StateStopped
	Source string // "file.yaml" or "file.yaml (document 2)", for messages
}

type document struct {
	instance.Spec `yaml:",inline"`
	State         string `yaml:"state"`
}

// Parse reads every document of r. Relative iso, kernel and initrd paths are resolved against
// baseDir (the manifest's own directory), because the daemon cannot know where the file was.
func Parse(r io.Reader, source, baseDir string) ([]Resource, error) {
	data, err := io.ReadAll(io.LimitReader(r, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", source, err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var out []Resource
	var errs []error
	for n := 1; ; n++ {
		var d document
		err := dec.Decode(&d)
		if errors.Is(err, io.EOF) {
			break
		}
		where := source
		if n > 1 || bytes.Contains(data, []byte("\n---")) {
			where = fmt.Sprintf("%s (document %d)", source, n)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", where, err))
			break // a decoder does not recover from a syntax error
		}
		if d.Name == "" && d.State == "" && d.Spec.Image == "" && d.Spec.ISO == "" {
			continue // an empty document, e.g. a trailing "---"
		}
		for _, p := range []*string{&d.ISO, &d.Kernel, &d.Initrd} {
			if *p != "" && !filepath.IsAbs(*p) {
				*p = filepath.Join(baseDir, *p)
			}
		}
		if d.State != "" && d.State != StateRunning && d.State != StateStopped {
			errs = append(errs, fmt.Errorf("%s: state must be %q or %q, got %q", where, StateRunning, StateStopped, d.State))
			continue
		}
		if err := d.Spec.WithDefaults().Validate(); err != nil {
			errs = append(errs, fmt.Errorf("%s: %s: %w", where, d.Name, err))
			continue
		}
		out = append(out, Resource{Spec: d.Spec, State: d.State, Source: where})
	}
	return out, errors.Join(errs...)
}

// Load reads manifests from paths: a file, a directory (its *.yaml and *.yml files, not
// recursive, in name order) or "-" for stdin. An instance named twice is an error, since
// the second would silently undo the first.
func Load(paths []string, stdin io.Reader) ([]Resource, error) {
	var all []Resource
	var errs []error
	for _, p := range paths {
		files := []string{p}
		if p != "-" {
			fi, err := os.Stat(p)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if fi.IsDir() {
				if files, err = yamlFiles(p); err != nil {
					errs = append(errs, err)
					continue
				}
				if len(files) == 0 {
					errs = append(errs, fmt.Errorf("%s: no .yaml or .yml files", p))
				}
			}
		}
		for _, f := range files {
			rs, err := parseFile(f, stdin)
			all = append(all, rs...)
			if err != nil {
				errs = append(errs, err)
			}
		}
	}
	seen := map[string]string{}
	for _, r := range all {
		if first, dup := seen[r.Spec.Name]; dup {
			errs = append(errs, fmt.Errorf("%s: instance %q is already defined in %s", r.Source, r.Spec.Name, first))
		}
		seen[r.Spec.Name] = r.Source
	}
	return all, errors.Join(errs...)
}

func parseFile(path string, stdin io.Reader) ([]Resource, error) {
	if path == "-" {
		cwd, _ := os.Getwd()
		return Parse(stdin, "stdin", cwd)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	return Parse(f, path, filepath.Dir(abs))
}

func yamlFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if ext := strings.ToLower(filepath.Ext(e.Name())); !e.IsDir() && (ext == ".yaml" || ext == ".yml") {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	sort.Strings(out)
	return out, nil
}

// Marshal renders specs as a manifest, one document each, that Parse reads back.
func Marshal(specs []instance.Spec) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	for _, s := range specs {
		if err := enc.Encode(s); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), enc.Close()
}
