package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/abcdlsj/ak/internal/config"
	"github.com/abcdlsj/ak/internal/core"
	"github.com/abcdlsj/ak/internal/gateway"
	"github.com/abcdlsj/ak/internal/out"
	"github.com/abcdlsj/ak/internal/quota"
	"github.com/abcdlsj/ak/internal/secrets"
	"github.com/spf13/cobra"
)

func newPoolCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "pool",
		Short: "Create and inspect multi-provider routing pools",
	}
	cmd.AddCommand(newPoolExplainCmd(), newPoolCreateCmd())
	return cmd
}

func newPoolExplainCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:               "explain <pool>",
		Aliases:           []string{"show", "status"},
		ValidArgsFunction: completeProviders,
		Short:             "Show a pool's tier rules, live quotas, cooldowns and which member runs next",
		Args:              cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadConfig()
			if err != nil {
				return err
			}
			name := args[0]
			p, ok := cfg.Providers[name]
			if !ok {
				return fmt.Errorf("provider %q does not exist; see `ak list`", name)
			}
			if !p.IsPool() {
				return fmt.Errorf("%q is not a pool (it is a direct %s provider)", name, p.Kind)
			}
			rep := explainPool(cmd.Context(), cfg, name, p)
			if asJSON {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(rep)
			}
			printPoolExplain(rep)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output as JSON")
	return cmd
}

func newPoolCreateCmd() *cobra.Command {
	var (
		kind     string
		tiers    []string
		routes   []string
		maps     []string
		model    string
		strategy string
		reserve  string
		prefer   string
	)
	cmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Create a multi-tier routing pool in one command",
		Long: `Create a routing pool with one or more priority tiers.

Each --tier uses the compact form:
  member1,member2[:strategy[:reserve[:prefer]]]

Examples:
  ak pool create work --kind claude \
    --tier kimi-a,kimi-b:smart:10%:soonest-reset \
    --tier openrouter/claude-sonnet-4-6:order \
    --route haiku=cheap-fast`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadConfig()
			if err != nil {
				return err
			}
			name := args[0]
			k, ok := config.ParseKind(kind)
			if !ok {
				return fmt.Errorf("invalid --kind %q; must be claude, codex, pi or agy", kind)
			}
			if len(tiers) == 0 {
				return fmt.Errorf("specify at least one --tier (e.g. --tier a,b:smart:10%%)")
			}
			var parsedTiers []config.Tier
			for _, spec := range tiers {
				t, err := parseTierSpec(spec, strategy, reserve, prefer)
				if err != nil {
					return err
				}
				parsedTiers = append(parsedTiers, t)
			}
			p := config.Provider{
				Kind:  k,
				Model: strings.TrimSpace(model),
			}
			if len(parsedTiers) == 1 {
				p.Members = parsedTiers[0].Members
				p.Strategy = parsedTiers[0].Strategy
				p.Reserve = parsedTiers[0].Reserve
				p.Prefer = parsedTiers[0].Prefer
			} else {
				p.Tiers = parsedTiers
			}
			if len(maps) > 0 {
				mm, err := parseMemberModels(maps)
				if err != nil {
					return err
				}
				p.MemberModels = mm
			}
			if len(routes) > 0 {
				rm, err := parseMemberModels(routes)
				if err != nil {
					return err
				}
				p.Routes = rm
			}
			if err := core.Add(cfg, name, p); err != nil {
				return err
			}
			if _, err := core.Sync(cfg, false); err != nil {
				warnf("ak: sync: %v", err)
			}
			fmt.Printf("created pool %s (%s, %d tier(s))\n", name, k, len(parsedTiers))
			return nil
		},
	}
	cmd.Flags().StringVar(&kind, "kind", string(config.KindClaude), "Engine kind: claude, codex, pi, agy")
	cmd.Flags().StringArrayVar(&tiers, "tier", nil, "Priority tier: m1,m2[:strategy[:reserve[:prefer]]] (repeatable)")
	cmd.Flags().StringArrayVar(&routes, "route", nil, "Model/tier route: keyword=target (repeatable)")
	cmd.Flags().StringArrayVar(&maps, "map", nil, "Per-member model mapping: member=model (repeatable)")
	cmd.Flags().StringVar(&model, "model", "", "Public model name served by the pool")
	cmd.Flags().StringVar(&strategy, "strategy", "", "Default tier strategy (order, rotate, least-used, smart)")
	cmd.Flags().StringVar(&reserve, "reserve", "", "Default tier reserve threshold (e.g. 10%)")
	cmd.Flags().StringVar(&prefer, "prefer", "", "Default smart preference (soonest-reset, most-left)")
	return cmd
}

func parseTierSpec(spec, defStrategy, defReserve, defPrefer string) (config.Tier, error) {
	parts := strings.Split(spec, ":")
	members := parseMemberList([]string{parts[0]})
	if len(members) == 0 {
		return config.Tier{}, fmt.Errorf("tier %q has no members", spec)
	}
	t := config.Tier{
		Members:  members,
		Strategy: defStrategy,
		Reserve:  defReserve,
		Prefer:   defPrefer,
	}
	if len(parts) >= 2 && strings.TrimSpace(parts[1]) != "" {
		t.Strategy = strings.TrimSpace(parts[1])
	}
	if len(parts) >= 3 && strings.TrimSpace(parts[2]) != "" {
		t.Reserve = strings.TrimSpace(parts[2])
	}
	if len(parts) >= 4 && strings.TrimSpace(parts[3]) != "" {
		t.Prefer = strings.TrimSpace(parts[3])
	}
	return t, nil
}

type poolExplainReport struct {
	Pool       string            `json:"pool"`
	Engine     string            `json:"engine"`
	Mode       string            `json:"mode"` // gateway | launch-time
	GatewayUp  bool              `json:"gateway_up,omitempty"`
	NextMember string            `json:"next_member,omitempty"`
	Tiers      []tierExplain     `json:"tiers"`
	Routes     map[string]string `json:"routes,omitempty"`
}

type tierExplain struct {
	Index    int             `json:"index"`
	Strategy string          `json:"strategy"`
	Reserve  string          `json:"reserve,omitempty"`
	Prefer   string          `json:"prefer,omitempty"`
	Members  []memberExplain `json:"members"`
}

type memberExplain struct {
	Name    string   `json:"name"`
	State   string   `json:"state"` // next | ready | reserved | spent | cooling | not-signed-in
	Reason  string   `json:"reason,omitempty"`
	LeftPct *float64 `json:"left_pct,omitempty"`
	Resets  string   `json:"resets,omitempty"`
	Cooling string   `json:"cooling,omitempty"`
}

func explainPool(ctx context.Context, cfg *config.Config, name string, p config.Provider) poolExplainReport {
	launchMode := cfg.IsLaunchTimePool(name)
	rep := poolExplainReport{
		Pool:   name,
		Engine: string(p.Kind),
		Mode:   "gateway",
		Routes: p.Routes,
	}
	if launchMode {
		rep.Mode = "launch-time"
	}

	// Read live gateway cooldowns if this is a gateway pool.
	coolingMap := map[string]time.Duration{}
	if !launchMode {
		if st, err := gateway.FetchStats(cfg.Settings.GatewayURL()); err == nil {
			rep.GatewayUp = true
			if ps, ok := st.Pools[name]; ok {
				for _, ms := range ps.Members {
					if ms.Cooling && ms.CoolingUntil != nil {
						if d := time.Until(*ms.CoolingUntil); d > 0 {
							coolingMap[ms.Name] = d
						}
					}
				}
			}
		}
	}

	// Fetch quotas concurrently for all leaves.
	leaves := cfg.Leaves(name)
	qctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	quotas := map[string]quota.Quota{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	res := secrets.Default()
	for _, leaf := range leaves {
		lp := cfg.ForQuota(cfg.Providers[leaf])
		wg.Add(1)
		go func(ln string, lprov config.Provider) {
			defer wg.Done()
			key, _ := res.Resolve(lprov)
			if lprov.Kind == config.KindAntigravity && lprov.Quota == "" && lprov.QuotaCmd == "" {
				lprov.Quota = "antigravity"
			}
			q := quota.Query(qctx, ln, lprov, key)
			mu.Lock()
			quotas[ln] = q
			mu.Unlock()
		}(leaf, lp)
	}
	wg.Wait()

	tiers := p.EffectiveTiers()
	for ti, tier := range tiers {
		reserve, _ := config.ParseReserve(tier.Reserve)
		te := tierExplain{
			Index:    ti + 1,
			Strategy: tier.Strategy,
			Reserve:  tier.Reserve,
			Prefer:   tier.Prefer,
		}
		var readyIdx []int
		for _, m := range tier.Members {
			me := memberExplain{Name: m, State: "ready"}
			mp := cfg.Providers[m]
			if launchMode && !mp.IsPool() && !isLaunchMemberSignedIn(mp) {
				me.State = "not-signed-in"
				me.Reason = "run `ak login " + m + "`"
				te.Members = append(te.Members, me)
				continue
			}
			if cd, ok := coolingMap[m]; ok {
				me.State = "cooling"
				me.Cooling = shortDuration(cd)
				me.Reason = "cooldown " + shortDuration(cd)
				te.Members = append(te.Members, me)
				continue
			}
			if q, ok := quotas[m]; ok && q.Error == "" && !q.NoSource {
				if score := scoreAntigravityQuota(q); score >= 0 {
					s := score
					me.LeftPct = &s
				}
				if r := q.NextReset(); r != nil {
					if d := time.Until(*r); d > 0 {
						me.Resets = shortDuration(d)
					}
				}
				if spent, back := q.Spent(); spent {
					me.State = "spent"
					if back != nil && time.Until(*back) > 0 {
						me.Reason = "spent, back in " + shortDuration(time.Until(*back))
					} else {
						me.Reason = "spent"
					}
				} else if reserve > 0 && me.LeftPct != nil && *me.LeftPct < reserve {
					me.State = "reserved"
					me.Reason = fmt.Sprintf("%.0f%% < %s reserve", *me.LeftPct, tier.Reserve)
				}
			}
			if me.State == "ready" {
				readyIdx = append(readyIdx, len(te.Members))
			}
			te.Members = append(te.Members, me)
		}

		// Pick the winning member in the first tier that has ready members.
		if rep.NextMember == "" && len(readyIdx) > 0 {
			best := readyIdx[0]
			if tier.Strategy == config.StrategySmart {
				sort.SliceStable(readyIdx, func(i, j int) bool {
					mi, mj := te.Members[readyIdx[i]], te.Members[readyIdx[j]]
					qi, qj := quotas[mi.Name], quotas[mj.Name]
					if tier.Prefer == config.PreferMostLeft {
						return agyQuotaBetter(scoreAntigravityQuota(qi), scoreAntigravityQuota(qj))
					}
					ri, rj := qi.NextReset(), qj.NextReset()
					if ri != nil && rj != nil && !ri.Equal(*rj) {
						return ri.Before(*rj)
					}
					if (ri != nil) != (rj != nil) {
						return ri != nil
					}
					return agyQuotaBetter(scoreAntigravityQuota(qi), scoreAntigravityQuota(qj))
				})
				best = readyIdx[0]
			}
			te.Members[best].State = "next"
			rep.NextMember = te.Members[best].Name
		}
		rep.Tiers = append(rep.Tiers, te)
	}
	return rep
}

func printPoolExplain(rep poolExplainReport) {
	mode := rep.Mode
	if rep.Mode == "gateway" {
		if rep.GatewayUp {
			mode += " (running)"
		} else {
			mode += " (not running)"
		}
	}
	fmt.Printf("%s  %s\n", out.Bold(rep.Pool), out.Dim(rep.Engine+" · "+mode))
	if rep.NextMember != "" {
		fmt.Printf("next: %s\n", out.OK("▶ "+rep.NextMember))
	}
	for _, t := range rep.Tiers {
		rule := t.Strategy
		if t.Reserve != "" {
			rule += " · reserve " + t.Reserve
		}
		if t.Prefer != "" {
			rule += " · prefer " + t.Prefer
		}
		fmt.Printf("\nTier %d  %s\n", t.Index, out.Dim(rule))
		for _, m := range t.Members {
			var badge string
			switch m.State {
			case "next":
				badge = out.OK("▶ next")
			case "ready":
				badge = out.Dim("ready")
			case "reserved":
				badge = out.Warn("skipped")
			case "spent", "cooling", "not-signed-in":
				badge = out.Err(m.State)
			}
			var info []string
			if m.LeftPct != nil {
				info = append(info, fmt.Sprintf("%.0f%% left", *m.LeftPct))
			}
			if m.Resets != "" {
				info = append(info, "resets "+m.Resets)
			}
			if m.Reason != "" {
				info = append(info, m.Reason)
			}
			fmt.Printf("  %-24s %-18s %s\n", m.Name, badge, out.Dim(strings.Join(info, " · ")))
		}
	}
	if len(rep.Routes) > 0 {
		fmt.Printf("\nRoutes\n")
		keys := make([]string, 0, len(rep.Routes))
		for k := range rep.Routes {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Printf("  %-14s → %s\n", k, rep.Routes[k])
		}
	}
}
