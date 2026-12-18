// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/runatlantis/atlantis/server/core/config/raw"
	tg "github.com/runatlantis/atlantis/server/core/terragrunt"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v4"
)

// TerragruntCompareCmd reports declared project metadata side by side. It
// never evaluates repository code or uses the server's credentials.
type TerragruntCompareCmd struct{}

type comparison struct {
	Dir        string
	Configured []raw.Project `json:",omitempty"`
	Discovered *tg.Unit      `json:",omitempty"`
}

func (*TerragruntCompareCmd) Init() *cobra.Command {
	return &cobra.Command{
		Use:   "terragrunt-compare REPO CONFIG",
		Short: "Compare static Terragrunt discovery with an existing Atlantis project list",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			f, err := os.Open(args[1])
			if err != nil {
				return err
			}
			defer f.Close()
			var config struct {
				Projects []raw.Project `yaml:"projects"`
			}
			if err = yaml.NewDecoder(f).Decode(&config); err != nil {
				return fmt.Errorf("reading Atlantis projects: %w", err)
			}
			idx, err := tg.NewCatalog(0).Index(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			units, err := idx.Target(".")
			if err != nil {
				return err
			}
			var dirs []string
			rows := map[string]*comparison{}
			row := func(dir string) *comparison {
				if rows[dir] == nil {
					rows[dir] = &comparison{Dir: dir}
					dirs = append(dirs, dir)
				}
				return rows[dir]
			}
			for _, p := range config.Projects {
				if p.Dir == nil {
					return fmt.Errorf("configured project missing dir")
				}
				d := row(filepath.ToSlash(filepath.Clean(*p.Dir)))
				d.Configured = append(d.Configured, p)
			}
			for i := range units {
				row(units[i].Dir).Discovered = &units[i]
			}
			slices.Sort(dirs)
			encoder := json.NewEncoder(cmd.OutOrStdout())
			for _, dir := range dirs {
				if err := encoder.Encode(rows[dir]); err != nil {
					return err
				}
			}
			return nil
		},
	}
}
