// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

// Package sweep loads and validates the declarative sweep configs that
// drive a run: which eval set, which providers (the report's columns),
// which seeds.
//
// Schema v1:
//   - eval_set.source is "file" (a YAML eval set) or
//     "dispatcher-events" (a set harvested from the dispatcher's event
//     stream). Each source has its own keys, decoded strictly.
//   - providers is an ordered list of {id, type, label, fake, params}.
//     id is unique and stable (it is part of each cell's identity);
//     label is the column caption and defaults to id; type picks the
//     backend; params are decoded strictly by that backend.
//   - seeds empty: each entry uses its own seed. Non-empty: one cell per
//     (entry, provider, seed), the listed seed overriding the entry's.
//   - unknown keys at any level are rejected.
package sweep

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/jamandtea-preserves/tcluster-art/evals/internal/source"
)

// CurrentSchemaVersion is the schema version configs must declare.
const CurrentSchemaVersion = 1

// Eval set source kinds.
const (
	SourceFile             = "file"
	SourceDispatcherEvents = "dispatcher-events"
)

// Config is a decoded, validated sweep configuration.
type Config struct {
	SchemaVersion int           `yaml:"schema_version"`
	Name          string        `yaml:"name"`
	Description   string        `yaml:"description,omitempty"`
	EvalSet       EvalSetConfig `yaml:"eval_set"`
	Providers     []Provider    `yaml:"providers"`
	Seeds         []int64       `yaml:"seeds,omitempty"`
	MLflow        MLflowConfig  `yaml:"mlflow,omitempty"`
	Output        OutputConfig  `yaml:"output,omitempty"`

	// BaseDir is the directory the config was loaded from. Relative
	// paths in the config resolve against it. Empty for Parse.
	BaseDir string `yaml:"-"`
}

// EvalSetConfig selects the entries to run. Source picks the kind;
// exactly one of File or Events is set after decoding.
type EvalSetConfig struct {
	Source string
	// Limit caps the number of entries used (0 = all).
	Limit  int
	File   *FileSetConfig
	Events *EventsSetConfig
}

// FileSetConfig is eval_set for source: file.
type FileSetConfig struct {
	Source string `yaml:"source"`
	Limit  int    `yaml:"limit,omitempty"`
	// Path to the eval-set YAML, relative to the sweep config.
	Path string `yaml:"path"`
}

// EventsSetConfig is eval_set for source: dispatcher-events. The run
// reads the harvested set ID from the local set store. When the set is
// not there yet and Events is given, the run harvests it first.
type EventsSetConfig struct {
	Source string `yaml:"source"`
	Limit  int    `yaml:"limit,omitempty"`
	ID     string `yaml:"id"`

	// Optional harvest-on-first-use settings; see source.EventsConfig.
	Events    string                     `yaml:"events,omitempty"`
	BlobsDir  string                     `yaml:"blobs_dir,omitempty"`
	From      string                     `yaml:"from,omitempty"`
	To        string                     `yaml:"to,omitempty"`
	Workflows []string                   `yaml:"workflows,omitempty"`
	Fields    map[string]source.FieldMap `yaml:"fields,omitempty"`
}

// SetID returns the eval set's ID when the config names it (dispatcher
// events); for file sets the ID lives in the file.
func (e EvalSetConfig) SetID() string {
	if e.Events != nil {
		return e.Events.ID
	}
	return ""
}

// UnmarshalYAML decodes eval_set strictly according to its source.
func (e *EvalSetConfig) UnmarshalYAML(node *yaml.Node) error {
	var probe struct {
		Source string `yaml:"source"`
	}
	if err := node.Decode(&probe); err != nil {
		return err
	}
	e.Source = probe.Source
	switch probe.Source {
	case SourceFile:
		var f FileSetConfig
		if err := strictDecode(node, &f); err != nil {
			return fmt.Errorf("eval_set (file): %w", err)
		}
		e.File, e.Limit = &f, f.Limit
	case SourceDispatcherEvents:
		var ev EventsSetConfig
		if err := strictDecode(node, &ev); err != nil {
			return fmt.Errorf("eval_set (dispatcher-events): %w", err)
		}
		e.Events, e.Limit = &ev, ev.Limit
	case "":
		return errors.New("sweep: eval_set.source is required (file or dispatcher-events)")
	default:
		return fmt.Errorf("sweep: eval_set.source %q not recognized (want file or dispatcher-events)", probe.Source)
	}
	return nil
}

// Provider is one column of the report. The orchestrator runs one cell
// per (entry, provider, seed).
type Provider struct {
	// ID is the provider block's unique, stable identifier. It is part
	// of every cell ID, so renaming it invalidates cached cells.
	ID string `yaml:"id"`
	// Type picks the backend ("comfyui-jobs", "openai-images").
	Type string `yaml:"type"`
	// Label is the report column caption. Defaults to ID. Changing it
	// does not invalidate cached cells.
	Label string `yaml:"label,omitempty"`
	// Fake swaps the backend for its offline fake (no network).
	Fake bool `yaml:"fake,omitempty"`
	// Params are backend-specific settings, decoded strictly by the
	// backend via DecodeParams.
	Params yaml.Node `yaml:"params,omitempty"`
}

// DecodeParams strictly decodes the provider's params into out.
// Missing params leave out unchanged.
func (p Provider) DecodeParams(out any) error {
	if p.Params.Kind == 0 {
		return nil
	}
	if err := strictDecode(&p.Params, out); err != nil {
		return fmt.Errorf("providers[%s].params: %w", p.ID, err)
	}
	return nil
}

// MLflowConfig declares the experiment name. The tracking URI comes from
// $MLFLOW_TRACKING_URI at run time; when it is unset nothing is logged.
type MLflowConfig struct {
	// Experiment defaults to "imgevals/<sweep name>".
	Experiment string `yaml:"experiment,omitempty"`
}

// OutputConfig sets where run outputs land locally.
type OutputConfig struct {
	// Dir is a local directory, relative to the working directory.
	// Default: <work-dir>/runs. To mirror runs to S3, pass
	// --store s3://bucket/prefix on the command line.
	Dir string `yaml:"dir,omitempty"`
}

// Load reads, decodes and validates a sweep config from disk.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read sweep config: %w", err)
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	cfg.BaseDir = filepath.Dir(abs)
	return cfg, nil
}

// Parse decodes and validates a sweep config from raw YAML bytes.
func Parse(data []byte) (*Config, error) {
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parse sweep config: %w", err)
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	cfg.applyDefaults()
	return &cfg, nil
}

// ResolvePath resolves a config-relative path.
func (c *Config) ResolvePath(p string) string {
	if p == "" || filepath.IsAbs(p) || isURI(p) || c.BaseDir == "" {
		return p
	}
	return filepath.Join(c.BaseDir, p)
}

func isURI(s string) bool {
	return strings.Contains(s, "://")
}

var safeID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func (c *Config) validate() error {
	if c.SchemaVersion != CurrentSchemaVersion {
		return fmt.Errorf("sweep: schema_version %d not supported (want %d)", c.SchemaVersion, CurrentSchemaVersion)
	}
	if c.Name == "" {
		return errors.New("sweep: name is required")
	}
	if err := c.EvalSet.validate(); err != nil {
		return err
	}
	if len(c.Providers) == 0 {
		return errors.New("sweep: providers must not be empty")
	}
	if err := validateProviders(c.Providers); err != nil {
		return err
	}
	if strings.HasPrefix(c.Output.Dir, "s3://") {
		return errors.New("sweep: output.dir must be a local directory; use --store s3://bucket/prefix to mirror runs to S3")
	}
	return nil
}

func (e *EvalSetConfig) validate() error {
	if e.Source == "" {
		return errors.New("sweep: eval_set is required")
	}
	if e.Limit < 0 {
		return fmt.Errorf("sweep: eval_set.limit must be >= 0, got %d", e.Limit)
	}
	switch {
	case e.File != nil:
		if e.File.Path == "" {
			return errors.New("sweep: eval_set.path is required for source: file")
		}
	case e.Events != nil:
		if !safeID.MatchString(e.Events.ID) {
			return fmt.Errorf("sweep: eval_set.id %q must be non-empty and use only letters, digits, '.', '_' and '-'", e.Events.ID)
		}
		if e.Events.Events != "" && e.Events.From == "" {
			return errors.New("sweep: eval_set.from is required when eval_set.events is set")
		}
		for wf, fm := range e.Events.Fields {
			if err := fm.Validate(); err != nil {
				return fmt.Errorf("sweep: eval_set.fields[%s]: %w", wf, err)
			}
		}
	}
	return nil
}

// validateProviders enforces non-empty, safe, unique ids; a type; and
// unique labels.
func validateProviders(providers []Provider) error {
	seenID := map[string]bool{}
	seenLabel := map[string]bool{}
	for i, p := range providers {
		if !safeID.MatchString(p.ID) {
			return fmt.Errorf("sweep: providers[%d].id %q must be non-empty and use only letters, digits, '.', '_' and '-'", i, p.ID)
		}
		if seenID[p.ID] {
			return fmt.Errorf("sweep: provider id %q is used twice; ids must be unique", p.ID)
		}
		seenID[p.ID] = true
		if p.Type == "" {
			return fmt.Errorf("sweep: providers[%d] (%s): type is required", i, p.ID)
		}
		label := p.Label
		if label == "" {
			label = p.ID
		}
		if seenLabel[label] {
			return fmt.Errorf("sweep: provider label %q is used twice; labels must be unique", label)
		}
		seenLabel[label] = true
	}
	return nil
}

func (c *Config) applyDefaults() {
	for i := range c.Providers {
		if c.Providers[i].Label == "" {
			c.Providers[i].Label = c.Providers[i].ID
		}
	}
	if c.MLflow.Experiment == "" {
		c.MLflow.Experiment = "imgevals/" + c.Name
	}
}

// strictDecode decodes a node rejecting unknown keys. yaml.Node.Decode
// is not strict, so the node is re-encoded and decoded with
// KnownFields.
func strictDecode(node *yaml.Node, out any) error {
	raw, err := yaml.Marshal(node)
	if err != nil {
		return err
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(out); err != nil {
		return err
	}
	return nil
}
