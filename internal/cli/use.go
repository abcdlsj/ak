package cli

import (
	"fmt"
	"os"
	"strings"

	"github.com/abcdlsj/ak/internal/bind"
	"github.com/abcdlsj/ak/internal/config"
	"github.com/abcdlsj/ak/internal/core"
	"github.com/abcdlsj/ak/internal/out"
	"github.com/spf13/cobra"
)

func newUseCmd() *cobra.Command {
	var (
		global bool
		off    bool
		all    bool
		engine string
	)
	cmd := &cobra.Command{
		Use:   "use [provider[:variant]|native]",
		Short: "Set what claude/codex/pi/agy run on here (or globally with -g)",
		Long: `Bind an engine to a provider in this repository/directory, or globally with -g.

  ak use work              # bind work's engine in this repo/directory
  ak use -g work           # set global default for work's engine
  ak use --off             # remove bindings in this repo/directory
  ak use -g --off claude   # clear global default for claude
  ak use                   # show what each engine runs on here
  ak use --all             # list all bindings and global defaults`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeTarget,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadConfig()
			if err != nil {
				return err
			}
			store, err := bind.Default()
			if err != nil {
				return err
			}
			wd, err := os.Getwd()
			if err != nil {
				return err
			}

			// Show mode: `ak use` or `ak use --all`
			if !off && len(args) == 0 {
				if all {
					return printBindings()
				}
				return showCurrentBindings(cfg, store, wd)
			}

			// Clear mode: `ak use --off [engine]` or `ak use -g --off [engine]`
			if off {
				targetEngine := engine
				if targetEngine == "" && len(args) == 1 {
					targetEngine = args[0]
				}
				var kinds []config.Kind
				if targetEngine != "" {
					k, ok := parseKind(targetEngine)
					if !ok {
						return fmt.Errorf("unknown engine %q; one of %s", targetEngine, kindList())
					}
					kinds = []config.Kind{k}
				} else {
					kinds = config.Kinds
				}
				if global {
					for _, k := range kinds {
						if err := core.SetEngineDefault(cfg, k, ""); err != nil {
							return err
						}
						out.Done(os.Stdout, "%s global default cleared", k.CommandName())
					}
					return nil
				}
				if targetEngine != "" {
					_, removed, err := store.Unset(wd, string(kinds[0]))
					if err != nil {
						return err
					}
					if !removed {
						out.Hint(os.Stdout, "no %s binding here", kinds[0].CommandName())
						return nil
					}
					out.Done(os.Stdout, "%s binding removed here", kinds[0].CommandName())
					return nil
				}
				_, removed, err := store.Unset(wd, "")
				if err != nil {
					return err
				}
				if !removed {
					out.Hint(os.Stdout, "no bindings here")
					return nil
				}
				out.Done(os.Stdout, "all bindings removed here")
				return nil
			}

			// Set mode: `ak use [-g] <provider[:variant]|native>`
			target := args[0]
			var kinds []config.Kind
			if engine != "" {
				k, ok := parseKind(engine)
				if !ok {
					return fmt.Errorf("unknown engine %q; one of %s", engine, kindList())
				}
				kinds = []config.Kind{k}
			}
			if target != bind.Native {
				name, _, _ := strings.Cut(target, ":")
				p, ok := cfg.Providers[name]
				if !ok {
					return fmt.Errorf("provider %q does not exist; see `ak list`", name)
				}
				if len(kinds) == 0 {
					kinds = []config.Kind{p.Kind}
				}
				if err := config.ValidateTarget(cfg, kinds[0], target); err != nil {
					return err
				}
			} else if len(kinds) == 0 {
				kinds = config.Kinds
			}

			for _, k := range kinds {
				if global {
					t := target
					if t == bind.Native {
						t = ""
					}
					if err := core.SetEngineDefault(cfg, k, t); err != nil {
						return err
					}
					out.Done(os.Stdout, "%s globally runs %s", k.CommandName(), describeTarget(target))
				} else {
					if _, err := store.Set(wd, string(k), target); err != nil {
						return err
					}
					out.Done(os.Stdout, "%s here runs %s", k.CommandName(), describeTarget(target))
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&global, "global", "g", false, "Set or clear the global default instead of this directory's binding")
	cmd.Flags().BoolVar(&off, "off", false, "Remove the binding (or global default with -g)")
	cmd.Flags().BoolVar(&all, "all", false, "List all directory bindings and global defaults")
	cmd.Flags().StringVar(&engine, "engine", "", "Engine to target ("+kindList()+"); defaults to the provider's kind")
	return cmd
}

func showCurrentBindings(cfg *config.Config, store *bind.Store, wd string) error {
	var rows [][]string
	for _, k := range config.Kinds {
		r, err := resolveEngine(cfg, store, k, wd)
		if err != nil {
			rows = append(rows, []string{k.CommandName(), out.Err("error"), err.Error()})
			continue
		}
		target := r.Target
		if target == "" {
			target = out.Dim("native")
		}
		rows = append(rows, []string{k.CommandName(), target, out.Dim(r.Source)})
	}
	out.Table(os.Stdout, []string{"ENGINE", "RUNS ON", "RULE"}, rows)
	return nil
}
