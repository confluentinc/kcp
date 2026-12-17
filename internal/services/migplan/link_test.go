package migplan

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/confluentinc/kcp/internal/services/clusterlink"
	"github.com/confluentinc/kcp/internal/services/migplan/reconcile"
)

type fakeLinkReader struct {
	mirrors         []clusterlink.MirrorTopic
	configs         map[string]string
	sourceClusterID string
	err             error
	cfgErr          error
	linkErr         error
	linkError       string
	forbidMirrors   *testing.T // when set, listing mirror topics fails the test
}

func (f *fakeLinkReader) ListMirrorTopics(_ context.Context, _ clusterlink.Config) ([]clusterlink.MirrorTopic, error) {
	if f.forbidMirrors != nil {
		f.forbidMirrors.Error("ListMirrorTopics must not be called")
	}
	return f.mirrors, f.err
}

func (f *fakeLinkReader) ListConfigs(_ context.Context, _ clusterlink.Config) (map[string]string, error) {
	return f.configs, f.cfgErr
}

func (f *fakeLinkReader) GetClusterLink(_ context.Context, _ clusterlink.Config) (*clusterlink.ClusterLink, error) {
	if f.linkErr != nil {
		return nil, f.linkErr
	}
	return &clusterlink.ClusterLink{SourceClusterID: f.sourceClusterID, LinkError: f.linkError}, nil
}

func TestClusterLinkStatusMapping(t *testing.T) {
	f := &fakeLinkReader{
		sourceClusterID: "src-cluster-99",
		mirrors: []clusterlink.MirrorTopic{
			{SourceTopicName: "a", MirrorStatus: clusterlink.MirrorStatusActive},
			{SourceTopicName: "b", MirrorStatus: clusterlink.MirrorStatusStopped},
			{SourceTopicName: "c", MirrorStatus: "PENDING_STOPPED"},
		}}
	ls, err := NewClusterLinkStatus(f, clusterlink.Config{}).LinkStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if ls.OffsetSyncEnabled {
		t.Error("OffsetSyncEnabled should be false when the config is absent")
	}
	if ls.SourceClusterID != "src-cluster-99" {
		t.Errorf("SourceClusterID = %q, want src-cluster-99", ls.SourceClusterID)
	}
	want := map[string]reconcile.MirrorState{
		"a": reconcile.MirrorActive,
		"b": reconcile.MirrorStopped,
		"c": reconcile.MirrorPending,
	}
	for k, v := range want {
		if ls.Mirrors[k] != v {
			t.Errorf("Mirrors[%q] = %v, want %v", k, ls.Mirrors[k], v)
		}
	}
	// a topic that is not a mirror is simply absent from the map (→ MirrorNone
	// via the zero value when the core looks it up)
	if _, ok := ls.Mirrors["not-a-mirror"]; ok {
		t.Error("a non-mirror topic must be absent from the map")
	}
}

// TestClusterLinkStatusOffsetSyncEnabled proves the provider reads
// consumer.offset.sync.enable from the LIVE link config (not a supplied flag):
// only an explicit "true" is on; any other value or its absence is off.
func TestClusterLinkStatusOffsetSyncEnabled(t *testing.T) {
	cases := []struct {
		name    string
		configs map[string]string
		want    bool
	}{
		{"explicit true", map[string]string{offsetSyncEnableConfig: "true"}, true},
		{"explicit false", map[string]string{offsetSyncEnableConfig: "false"}, false},
		{"absent (link default)", map[string]string{"some.other.config": "x"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeLinkReader{configs: c.configs}
			ls, err := NewClusterLinkStatus(f, clusterlink.Config{}).LinkStatus(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if ls.OffsetSyncEnabled != c.want {
				t.Errorf("OffsetSyncEnabled = %v, want %v", ls.OffsetSyncEnabled, c.want)
			}
		})
	}
}

func TestClusterLinkStatusError(t *testing.T) {
	// a mirror-list error propagates
	if _, err := NewClusterLinkStatus(&fakeLinkReader{err: errors.New("mirror boom")}, clusterlink.Config{}).LinkStatus(context.Background()); err == nil {
		t.Fatal("expected the mirror-list error to propagate")
	}
	// a config-read error propagates too
	if _, err := NewClusterLinkStatus(&fakeLinkReader{cfgErr: errors.New("config boom")}, clusterlink.Config{}).LinkStatus(context.Background()); err == nil {
		t.Fatal("expected the config-read error to propagate")
	}
	// a link-describe error propagates too
	if _, err := NewClusterLinkStatus(&fakeLinkReader{linkErr: errors.New("describe boom")}, clusterlink.Config{}).LinkStatus(context.Background()); err == nil {
		t.Fatal("expected the link-describe error to propagate")
	}
}

func TestMapStatus(t *testing.T) {
	cases := []struct {
		status string
		want   reconcile.MirrorState
	}{
		{"ACTIVE", reconcile.MirrorActive},
		{"STOPPED", reconcile.MirrorStopped},
		{"PENDING_STOPPED", reconcile.MirrorPending},
		{"FAILED", reconcile.MirrorBad},
		{"LINK_FAILED", reconcile.MirrorBad},
		{"SOURCE_UNAVAILABLE", reconcile.MirrorBad},
		{"PAUSED", reconcile.MirrorBad},
		{"LINK_PAUSED", reconcile.MirrorBad},
		{"PENDING_MIRROR", reconcile.MirrorBad},
		{"PENDING_SYNCHRONIZE", reconcile.MirrorBad},
		{"PENDING_SETUP_FOR_RESTORE", reconcile.MirrorBad},
		{"PENDING_RESTORE", reconcile.MirrorBad},
		{"", reconcile.MirrorBad},
		{"SOMETHING_NEW", reconcile.MirrorBad},
	}
	for _, c := range cases {
		t.Run(c.status, func(t *testing.T) {
			if got := mapStatus(c.status); got != c.want {
				t.Fatalf("mapStatus(%q) = %v, want %v", c.status, got, c.want)
			}
		})
	}
}

func TestClusterLinkStatusLinkMirrorsKeepBothNamesAndTheRawStatus(t *testing.T) {
	f := &fakeLinkReader{mirrors: []clusterlink.MirrorTopic{
		{SourceTopicName: "payments", MirrorTopicName: "payments", MirrorStatus: clusterlink.MirrorStatusStopped},
		{SourceTopicName: "orders", MirrorTopicName: "pfx.orders", MirrorStatus: "PAUSED"},
	}}

	ls, err := NewClusterLinkStatus(f, clusterlink.Config{}).LinkStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	want := []reconcile.LinkMirror{
		{SourceTopic: "orders", MirrorTopic: "pfx.orders", State: reconcile.MirrorBad, Status: "PAUSED"},
		{SourceTopic: "payments", MirrorTopic: "payments", State: reconcile.MirrorStopped, Status: "STOPPED"},
	}
	if !reflect.DeepEqual(ls.LinkMirrors, want) {
		t.Errorf("LinkMirrors = %+v, want %+v (sorted by source name)", ls.LinkMirrors, want)
	}
	if ls.Mirrors["orders"] != reconcile.MirrorBad || ls.Mirrors["payments"] != reconcile.MirrorStopped {
		t.Errorf("Mirrors = %v: the source-keyed map AAO and TBM read must be unchanged", ls.Mirrors)
	}
}

func TestClusterLinkStatus_ReportsModeAndError(t *testing.T) {
	f := &fakeLinkReader{configs: map[string]string{"link.mode": "BIDIRECTIONAL"}, linkError: "NO_ERROR"}
	ls, err := NewClusterLinkStatus(f, clusterlink.Config{}).LinkStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if ls.Mode != "BIDIRECTIONAL" || ls.Error != "NO_ERROR" {
		t.Errorf("Mode, Error = %q, %q; want BIDIRECTIONAL, NO_ERROR", ls.Mode, ls.Error)
	}
	if got := ls.Facts(); got != (reconcile.LinkFacts{OffsetSyncEnabled: false, Mode: "BIDIRECTIONAL", Error: "NO_ERROR"}) {
		t.Errorf("Facts() = %+v", got)
	}
}

func TestClusterLinkMetadata_ReadsNoMirrors(t *testing.T) {
	f := &fakeLinkReader{
		sourceClusterID: "src-1",
		configs:         map[string]string{offsetSyncEnableConfig: "true"},
		forbidMirrors:   t,
	}
	ls, err := NewClusterLinkStatus(f, clusterlink.Config{}).LinkMetadata(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !ls.OffsetSyncEnabled || ls.SourceClusterID != "src-1" {
		t.Errorf("got %+v, want offset sync on and source src-1", ls)
	}
	if len(ls.Mirrors) != 0 || len(ls.LinkMirrors) != 0 {
		t.Errorf("metadata must carry no mirrors, got %+v", ls)
	}
}

func TestClusterLinkMetadata_MissingLinkIsDescribeError(t *testing.T) {
	f := &fakeLinkReader{linkErr: errors.New("not found"), forbidMirrors: t, err: errors.New("mirror list must not run")}
	_, err := NewClusterLinkStatus(f, clusterlink.Config{}).LinkMetadata(context.Background())
	if err == nil || err.Error() != "describing cluster link: not found" {
		t.Fatalf("err = %v, want 'describing cluster link: not found'", err)
	}
}

func TestClusterLinkMetadata_ConfigError(t *testing.T) {
	f := &fakeLinkReader{cfgErr: errors.New("config boom"), forbidMirrors: t}
	_, err := NewClusterLinkStatus(f, clusterlink.Config{}).LinkMetadata(context.Background())
	if err == nil || err.Error() != "reading cluster-link configs: config boom" {
		t.Fatalf("err = %v", err)
	}
}
