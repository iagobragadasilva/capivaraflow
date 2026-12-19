package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"

	"capivaraflow/internal/config"
)

func (c *cli) configCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Create, check and show the server configuration",
		Long: `The server reads its settings from a YAML file, CAPIVARAFLOW_* environment
variables and flags (in that order of precedence, flags first).

  capi local config init         write a commented config file to fill in
  capi local config validate     check a file for typos and wrong values
  capi local config show         print the settings in effect (secrets hidden)
  capi local config example      print the commented file with every default`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return c.showConfig("yaml") },
	}
	var output string
	show := &cobra.Command{
		Use:   "show",
		Short: "Print the settings in effect, with secrets hidden",
		Example: `  capi local config show
  capi local config show -o env     # as CAPIVARAFLOW_* variables, for an environment file`,
		Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error { return c.showConfig(output) },
	}
	show.Flags().StringVarP(&output, "output", "o", "yaml", "yaml, json or env")

	example := &cobra.Command{
		Use:         "example",
		Short:       "Print a commented config file with every key and its default",
		Annotations: map[string]string{noConfig: "1"},
		Args:        cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			_, err := os.Stdout.Write(config.Example())
			return err
		},
	}

	var force bool
	var out string
	initCmd := &cobra.Command{
		Use:   "init",
		Short: "Write a commented config file to fill in",
		Long: `Writes a config file with every key, its explanation and its current value:
the defaults, changed by any CAPIVARAFLOW_* variables or flags given. Secrets are
always left empty. It never overwrites a file unless --force is given.`,
		Example: `  capi local config init                      # ./capivaraflow.yaml
  capi local config init -o /etc/capivaraflow/capivaraflow.yaml
  CAPIVARAFLOW_PORT=8000 capi local config init    # start from other values`,
		Annotations: map[string]string{noConfig: "1"},
		Args:        cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			if out == "" {
				out = "capivaraflow.yaml"
			}
			data := config.Template(func(k config.Key) any { return c.v.Get(k.Name) })
			flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
			if force {
				flags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
			}
			if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
				return err
			}
			f, err := os.OpenFile(out, flags, 0o640)
			if errors.Is(err, fs.ErrExist) {
				return fmt.Errorf("%s already exists; use --force to replace it", out)
			}
			if err != nil {
				return err
			}
			if _, err := f.Write(data); err != nil {
				f.Close()
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "Wrote %s. Edit it, then check it with: capi local config validate %s\n", out, out)
			return nil
		},
	}
	initCmd.Flags().StringVarP(&out, "output", "o", "", "file to write (default ./capivaraflow.yaml)")
	initCmd.Flags().BoolVar(&force, "force", false, "replace an existing file")

	validate := &cobra.Command{
		Use:   "validate [file]",
		Short: "Check a config file for unknown keys and wrong values",
		Example: `  capi local config validate
  capi local config validate /opt/capivaraflow/config.yaml`,
		Annotations: map[string]string{noConfig: "1"},
		Args:        cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			file := c.cfgFile
			if len(args) == 1 {
				file = args[0]
			}
			if file == "" {
				v := config.New()
				if err := config.ReadFile(v, ""); err != nil {
					return err
				}
				if file = v.ConfigFileUsed(); file == "" {
					return errors.New("no config file found; name one, or create it with: capi local config init")
				}
			}
			data, err := os.ReadFile(file)
			if err != nil {
				return err
			}
			probs := config.Validate(data)
			errs := 0
			for _, p := range probs {
				level := "error"
				if p.Warning {
					level = "warning"
				} else {
					errs++
				}
				fmt.Printf("%s: %s: %s\n", file, level, p)
			}
			if errs > 0 {
				return fmt.Errorf("%d problem(s) in %s", errs, file)
			}
			if len(probs) == 0 {
				fmt.Printf("%s: ok\n", file)
			}
			return nil
		},
	}
	cmd.AddCommand(show, example, initCmd, validate)
	return cmd
}

func (c *cli) showConfig(format string) error {
	eff := config.Effective(c.v)
	if f := c.v.ConfigFileUsed(); f != "" {
		fmt.Fprintln(os.Stderr, "# file:", f)
	} else {
		fmt.Fprintln(os.Stderr, "# no config file found; using flags, environment and defaults")
	}
	switch format {
	case "yaml", "":
		b, err := yaml.Marshal(config.Nested(eff))
		if err != nil {
			return err
		}
		_, err = os.Stdout.Write(b)
		return err
	case "json":
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(config.Nested(eff))
	case "env":
		keys := make([]string, 0, len(eff))
		for k := range eff {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := eff[k]
			s := fmt.Sprint(v)
			if l, ok := v.([]string); ok {
				s = strings.Join(l, ",")
			} else if l, ok := v.([]any); ok {
				parts := make([]string, len(l))
				for i, x := range l {
					parts[i] = fmt.Sprint(x)
				}
				s = strings.Join(parts, ",")
			}
			fmt.Printf("%s=%s\n", config.EnvName(k), s)
		}
		return nil
	}
	return fmt.Errorf("unknown output %q: use yaml, json or env", format)
}
