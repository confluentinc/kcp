package rs

import (
	"context"
	"testing"

	"github.com/confluentinc/kcp/internal/services/migplan"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInitialize_RefusesAResultItCannotRun(t *testing.T) {
	tests := []struct {
		name    string
		edit    func(*migplan.Result) *migplan.Result
		wantErr string
	}{
		{name: "no result", edit: func(*migplan.Result) *migplan.Result { return nil }, wantErr: "no reconcile result"},
		{name: "refused", edit: func(r *migplan.Result) *migplan.Result {
			r.Refused, r.Reasons = true, []string{"a: no mirror row", "b: no mirror row"}
			return r
		}, wantErr: "reconcile plan refused:\na: no mirror row\nb: no mirror row"},
		{name: "another mode", edit: func(r *migplan.Result) *migplan.Result {
			r.Mode = reconcile.ModeStatic
			return r
		}, wantErr: `reconcile planned mode "static"`},
		{name: "no reversal", edit: func(r *migplan.Result) *migplan.Result {
			r.Reversal = nil
			return r
		}, wantErr: "without its reversal"},
		{name: "artifacts missing, named in order", edit: func(r *migplan.Result) *migplan.Result {
			r.SwitchoverYAML, r.FenceYAML = "", ""
			return r
		}, wantErr: "without its fence, switch artifact(s)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld()
			run := newRun(t, w, w.gateway())

			err := run.a.Initialize(context.Background(), run.config, tt.edit(planFixture()))

			require.ErrorContains(t, err, tt.wantErr)
			assert.Empty(t, run.config.FenceYAML, "a failed initialize leaves the config alone")
		})
	}
}

func TestUnfence_RefusedPastTheLine(t *testing.T) {
	w := newWorld()
	run := newRun(t, w, w.gateway())
	run.at(t, planFixture())
	run.a.reverseSubmitted = true

	require.ErrorIs(t, run.a.unfenceGateway(context.Background(), run.config), ErrUnfencePastLine)

	assert.Empty(t, w.log.Entries(), "no check and no patch")
}
