package zfs_tuner

import (
	"context"
	"fmt"

	"github.com/pkg/errors"
	"github.com/wrouesnel/ctxstdio"

	"github.com/wrouesnel/zfs-tuner/pkg/experiment"
	"github.com/wrouesnel/zfs-tuner/pkg/rules"
	"github.com/wrouesnel/zfs-tuner/pkg/zfstuner"
)

// ApplyCmd applies the winning changes of an experiment results file.
type ApplyCmd struct {
	File    string   `arg:""                                                                                                help:"Results file written by zfs-tuner experiment"`
	Trial   []string `help:"Apply only these winning trials (IDs or patterns)"`
	Persist bool     `help:"Also persist the changes across reboots"`
	DryRun  bool     `help:"Show what would change, without changing anything"                                              name:"dry-run"`
	Force   bool     `help:"Apply even if the results are from another host, or a setting has changed since the experiment"`
}

// Run implements the command.
func (a *ApplyCmd) Run(ctx context.Context, sys *zfstuner.Host) error {
	out := ctxstdio.StdOut(ctx)
	res, err := experiment.LoadResults(sys.Fs, a.File)
	if err != nil {
		return err
	}
	if host := sys.Tuner().HostName(); res.Host != host && !a.Force {
		return errors.Errorf("%s was measured on %s, not %s: its results may not hold here (--force to apply anyway)", a.File, res.Host, host)
	}

	fmt.Fprintf(out, "Experiments of %s on %s:\n", res.CreatedAt.Local().Format("2006-01-02 15:04"), res.Host)
	for _, r := range res.Results {
		if len(a.Trial) > 0 && !zfstuner.Matches(r.Trial.ID, a.Trial) {
			continue
		}
		fmt.Fprintf(out, "  %-12s %s: %s\n", r.Verdict, r.Trial.ID, r.Reason)
	}
	winners := res.Winners(a.Trial...)
	if len(winners) == 0 {
		fmt.Fprintln(out, "No trial won, so there is nothing to apply.")
		return nil
	}
	changes, err := res.Changes(a.Trial...)
	if err != nil {
		return err
	}
	checks, err := sys.Check(ctx, changes)
	if err != nil {
		return err
	}

	var apply []rules.Action
	drifted := 0
	fmt.Fprintln(out, "\nChanges:")
	for _, c := range checks {
		before := c.Action.Current
		if before == "" {
			before = "?"
		}
		switch c.State {
		case zfstuner.ToApply:
			fmt.Fprintf(out, "  [apply]        %s   (now %s)\n", c.Action.Description, c.Now)
			apply = append(apply, c.Action)
		case zfstuner.AlreadySet:
			fmt.Fprintf(out, "  [already set]  %s\n", c.Action.Description)
			if a.Persist {
				// Applying it again is harmless, and journals it so --persist records it.
				apply = append(apply, c.Action)
			}
		case zfstuner.Drifted:
			drifted++
			fmt.Fprintf(out, "  [drifted]      %s   (now %s; the experiment started from %s)\n", c.Action.Description, c.Now, before)
			if a.Force {
				apply = append(apply, c.Action)
			}
		}
	}
	if len(winners) > 1 {
		fmt.Fprintln(out, "\nNote: each trial was tested on its own; together they haven't been tested. Apply them one at a time with --trial to be sure.")
	}
	if drifted > 0 && !a.Force {
		return errors.Errorf("%d setting(s) changed since the experiment, so its result may not hold: rerun the experiment, or apply anyway with --force", drifted)
	}
	if len(apply) == 0 {
		fmt.Fprintln(out, "\nNothing to change.")
		return nil
	}
	if a.DryRun {
		fmt.Fprintln(out, "\nDry run: rerun without --dry-run to make these changes.")
		return nil
	}
	return applyAndReport(ctx, sys, "apply "+a.File, apply, a.Persist)
}
