package rs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/confluentinc/kcp/internal/manifest"
	"github.com/confluentinc/kcp/internal/retry"
	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/confluentinc/kcp/internal/tracing"
)

const (
	defaultOffsetSyncConfirmTimeout = 10 * time.Second
	defaultOffsetCatchUpTimeout     = 60 * time.Second

	// linkConfigCallTimeout bounds one link-config read or write, retries included.
	linkConfigCallTimeout = retry.Budget + 2*clusterlink.RequestTimeout
)

// ErrOffsetSyncNotPaused is returned when a copy of the link still reads consumer offset sync on after the pause.
var ErrOffsetSyncNotPaused = errors.New("consumer offset sync is not confirmed off on both copies of the link")

var bothSides = []reconcile.Side{reconcile.SideSource, reconcile.SideTarget}

func (p Policy) offsetSyncConfirmTimeout() time.Duration {
	if p.OffsetSyncConfirmTimeout <= 0 {
		return defaultOffsetSyncConfirmTimeout
	}
	return p.OffsetSyncConfirmTimeout
}

func (p Policy) offsetCatchUpTimeout() time.Duration {
	if p.OffsetCatchUpTimeout <= 0 {
		return defaultOffsetCatchUpTimeout
	}
	return p.OffsetCatchUpTimeout
}

func (p Policy) workers() int {
	if p.Workers <= 0 {
		return manifest.DefaultOffsetSyncConcurrency
	}
	return p.Workers
}

// pausesOffsetSync reports whether the manifest declared the offset-sync baseline, which makes kcp pause the link
// copies' sync for the cutover and restore it after. Without it, the plan refused unless sync is off on both.
func (a *RSActions) pausesOffsetSync() bool { return a.deps.Input.OffsetSync != nil }

func (a *RSActions) linkConfigs(ctx context.Context, s reconcile.Side) (map[string]string, error) {
	link := a.deps.Link(s)
	callCtx, cancel := context.WithTimeout(ctx, linkConfigCallTimeout)
	defer cancel()
	cfg, err := link.Client.ListConfigs(callCtx, link.Config)
	if err != nil {
		return nil, fmt.Errorf("reading %s's copy of the link: %w", a.deps.Input.ClusterLabel(s), err)
	}
	return cfg, nil
}

func (a *RSActions) liveOffsetSync(ctx context.Context, s reconcile.Side) (bool, error) {
	cfg, err := a.linkConfigs(ctx, s)
	if err != nil {
		return false, err
	}
	return cfg[manifest.LinkConfigOffsetSyncEnable] == "true", nil
}

func (a *RSActions) setOffsetSync(ctx context.Context, s reconcile.Side, on bool) error {
	link := a.deps.Link(s)
	value := fmt.Sprint(on)
	callCtx, cancel := context.WithTimeout(ctx, linkConfigCallTimeout)
	defer cancel()
	if err := link.Client.AlterConfigs(callCtx, link.Config, []clusterlink.ConfigAlteration{
		{Name: manifest.LinkConfigOffsetSyncEnable, Value: value, Operation: clusterlink.OperationSet},
	}); err != nil {
		return fmt.Errorf("setting %s=%s on %s's copy of the link: %w", manifest.LinkConfigOffsetSyncEnable, value, a.deps.Input.ClusterLabel(s), err)
	}
	return nil
}

// PauseOffsetSync turns consumer offset sync off on every copy of the link that has it on, whatever its declared
// baseline: a copy left syncing during the cutover would bring back the link's own group-offset copy on the side
// entered, or pull stale offsets onto the side left once its topics are mirrors. It then reads both copies back
// until both report it off, so the reversal does not race a config change still propagating. It passes through
// when no baseline is declared.
func (a *RSActions) PauseOffsetSync(ctx context.Context, p Policy) error {
	if !a.pausesOffsetSync() {
		tracing.MarkSkipped(ctx, "pause_not_requested")
		a.reporter.Detail("Offset-sync pause not requested — nothing to pause")
		return nil
	}
	for _, s := range bothSides {
		on, err := a.liveOffsetSync(ctx, s)
		if err != nil {
			return err
		}
		if !on {
			continue
		}
		if err := a.setOffsetSync(ctx, s, false); err != nil {
			return err
		}
		a.reporter.Success("%s set to false on %s", manifest.LinkConfigOffsetSyncEnable, a.deps.Input.ClusterLabel(s))
	}

	deadline := time.Now().Add(p.offsetSyncConfirmTimeout())
	for {
		var stillOn []string
		for _, s := range bothSides {
			on, err := a.liveOffsetSync(ctx, s)
			if err != nil {
				return err
			}
			if on {
				stillOn = append(stillOn, a.deps.Input.ClusterLabel(s))
			}
		}
		if len(stillOn) == 0 {
			a.reporter.Success("Consumer offset sync confirmed off on both copies of the link")
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("%w: still on for %v after %s", ErrOffsetSyncNotPaused, stillOn, p.offsetSyncConfirmTimeout())
		}
		if err := tracing.Wait(ctx, "offset_sync_confirm", p.interval()); err != nil {
			return err
		}
	}
}

// RestoreOffsetSync sets every copy of the link whose consumer offset sync differs from its declared baseline back
// to it, tries every copy and returns every failure, then reads both copies back until each holds its baseline.
// Last it warns about a group filter on any copy declared enabled that the plan's rule rejects: kcp never writes the
// filter, so that is not a failure. It passes through when no baseline is declared.
func (a *RSActions) RestoreOffsetSync(ctx context.Context, p Policy) error {
	if !a.pausesOffsetSync() {
		tracing.MarkSkipped(ctx, "pause_not_requested")
		a.reporter.Detail("Offset-sync pause not requested — nothing to restore")
		return nil
	}
	var errs []error
	restored := false
	for _, s := range bothSides {
		want := a.deps.Input.OffsetSync.Enabled(s)
		on, err := a.liveOffsetSync(ctx, s)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if on == want {
			continue
		}
		if err := a.setOffsetSync(ctx, s, want); err != nil {
			errs = append(errs, err)
			continue
		}
		restored = true
		a.reporter.Success("%s set back to %t on %s", manifest.LinkConfigOffsetSyncEnable, want, a.deps.Input.ClusterLabel(s))
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	if !restored {
		tracing.MarkSkipped(ctx, "at_baseline")
		a.reporter.Detail("Consumer offset sync already matches the declared baseline — nothing to restore")
	}
	cfgs, err := a.awaitOffsetSyncBaseline(ctx, p)
	if err != nil {
		return err
	}
	a.warnOnGroupFilters(cfgs)
	return nil
}

// ErrOffsetSyncNotRestored is returned when a copy of the link does not read back its declared consumer offset sync
// after the restore.
var ErrOffsetSyncNotRestored = errors.New("consumer offset sync does not read back as declared on every copy of the link")

// awaitOffsetSyncBaseline reads both copies until each reports its declared consumer offset sync, bounded by the
// confirm wait, and returns the configs it read last.
func (a *RSActions) awaitOffsetSyncBaseline(ctx context.Context, p Policy) (map[reconcile.Side]map[string]string, error) {
	deadline := time.Now().Add(p.offsetSyncConfirmTimeout())
	for {
		cfgs := map[reconcile.Side]map[string]string{}
		var off []string
		for _, s := range bothSides {
			cfg, err := a.linkConfigs(ctx, s)
			if err != nil {
				return nil, err
			}
			cfgs[s] = cfg
			if want := a.deps.Input.OffsetSync.Enabled(s); (cfg[manifest.LinkConfigOffsetSyncEnable] == "true") != want {
				off = append(off, fmt.Sprintf("%s (declared %t)", a.deps.Input.ClusterLabel(s), want))
			}
		}
		if len(off) == 0 {
			return cfgs, nil
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("%w: %v after %s", ErrOffsetSyncNotRestored, off, p.offsetSyncConfirmTimeout())
		}
		if err := tracing.Wait(ctx, "offset_sync_confirm", p.interval()); err != nil {
			return nil, err
		}
	}
}

func (a *RSActions) warnOnGroupFilters(cfgs map[reconcile.Side]map[string]string) {
	for _, s := range bothSides {
		if !a.deps.Input.OffsetSync.Enabled(s) {
			continue
		}
		if problem := reconcile.GroupFilterProblem(cfgs[s][manifest.LinkConfigOffsetGroupFilters]); problem != "" {
			a.reporter.warn("%s's copy of the link has %s=true, but its %s %s; %s", a.deps.Input.ClusterLabel(s),
				manifest.LinkConfigOffsetSyncEnable, manifest.LinkConfigOffsetGroupFilters, problem, reconcile.GroupFilterFix)
		}
	}
}

// restoreOffsetSyncAfterRollback is RestoreOffsetSync after a rollback unfenced the route. It soft-fails: the unfence
// landed and the run is already failing, so a failure prints what to set by hand and is returned only for the
// rollback's span. It ignores cancellation, so a signal after the unfence cannot cut it short.
func (a *RSActions) restoreOffsetSyncAfterRollback(ctx context.Context, p Policy) error {
	if !a.pausesOffsetSync() {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	var errs []error
	for _, s := range bothSides {
		want := a.deps.Input.OffsetSync.Enabled(s)
		if err := a.setOffsetSync(ctx, s, want); err != nil {
			a.reporter.Remediation("Gateway unfenced but %v — set %s back by hand to %t on %s", err, manifest.LinkConfigOffsetSyncEnable, want, a.deps.Input.ClusterLabel(s))
			errs = append(errs, err)
			continue
		}
		a.reporter.Success("%s set back to %t on %s", manifest.LinkConfigOffsetSyncEnable, want, a.deps.Input.ClusterLabel(s))
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	cfgs, err := a.awaitOffsetSyncBaseline(ctx, p)
	if err != nil {
		a.reporter.Remediation("Gateway unfenced but %v — set %s back by hand", err, manifest.LinkConfigOffsetSyncEnable)
		return err
	}
	a.warnOnGroupFilters(cfgs)
	return nil
}
