//go:build e2e

package e2ekit

import (
	"crypto/tls"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/IBM/sarama"
	"github.com/confluentinc/kcp/internal/client"
	"github.com/stretchr/testify/require"
)

// Cluster is one CP cluster the harness talks to directly: PLAINTEXT when
// SASLUser is empty, else SASL_SSL PLAIN.
type Cluster struct {
	Name         string // "source" or "destination", for messages
	Bootstrap    string
	SASLUser     string
	SASLPassword string
	ClientID     string
}

// GroupClient is kcp's own consumer-group client, closed when the test ends.
func (c Cluster) GroupClient(t *testing.T) *client.ConsumerGroupClient {
	t.Helper()
	opt := client.WithUnauthenticatedPlaintextAuth()
	if c.SASLUser != "" {
		opt = client.WithSASLPlainAuth(c.SASLUser, c.SASLPassword, "", true)
	}
	gc, err := client.NewConsumerGroupClient([]string{c.Bootstrap}, "", opt)
	require.NoErrorf(t, err, "connect a consumer-group client to the %s", c.Name)
	t.Cleanup(func() { _ = gc.Close() })
	return gc
}

// Admin is a plain sarama admin for what kcp's client doesn't do, closed when
// the test ends.
func (c Cluster) Admin(t *testing.T) sarama.ClusterAdmin {
	t.Helper()
	cfg := sarama.NewConfig()
	cfg.Version = sarama.V3_8_0_0
	cfg.ClientID = c.ClientID
	if c.SASLUser != "" {
		cfg.Net.SASL.Enable = true
		cfg.Net.SASL.Mechanism = sarama.SASLTypePlaintext
		cfg.Net.SASL.User = c.SASLUser
		cfg.Net.SASL.Password = c.SASLPassword
		cfg.Net.TLS.Enable = true
		// The destination's certificate is signed by setup's throwaway CA.
		cfg.Net.TLS.Config = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // test-only cluster
	}
	a, err := sarama.NewClusterAdmin([]string{c.Bootstrap}, cfg)
	require.NoErrorf(t, err, "connect an admin client to the %s", c.Name)
	t.Cleanup(func() { _ = a.Close() })
	return a
}

// DeleteAllGroups deletes every consumer group and returns how many it found.
// A group whose members are still leaving is retried until the deadline.
func (c Cluster) DeleteAllGroups(t *testing.T) int {
	t.Helper()
	listing, err := c.GroupClient(t).ListGroupsAllBrokers(t.Context())
	require.NoErrorf(t, err, "list the %s's groups", c.Name)
	admin := c.Admin(t)
	deadline := time.Now().Add(90 * time.Second)
	for _, l := range listing {
		for {
			err := admin.DeleteConsumerGroup(l.GroupID)
			if err == nil || errors.Is(err, sarama.ErrGroupIDNotFound) {
				break
			}
			if errors.Is(err, sarama.ErrNonEmptyGroup) && time.Now().Before(deadline) {
				time.Sleep(2 * time.Second)
				continue
			}
			require.NoErrorf(t, err, "delete group %s on the %s", l.GroupID, c.Name)
		}
	}
	return len(listing)
}

// RequireNoGroups asserts the cluster lists no consumer group.
func (c Cluster) RequireNoGroups(t *testing.T) {
	t.Helper()
	after, err := c.GroupClient(t).ListGroupsAllBrokers(t.Context())
	require.NoError(t, err)
	var left []string
	for _, l := range after {
		left = append(left, l.GroupID)
	}
	sort.Strings(left)
	require.Emptyf(t, left, "every group on the %s must be gone", c.Name)
}

// WaitGroupState waits until group has the given state (case-insensitive) and
// at least members members, as DescribeGroups reports it.
func (c Cluster) WaitGroupState(t *testing.T, group, state string, members int, timeout time.Duration) {
	t.Helper()
	gc := c.GroupClient(t)
	var lastErr error
	deadline := time.Now().Add(timeout)
	for {
		ds, err := gc.DescribeGroups([]string{group})
		switch {
		case err != nil:
			lastErr = err
			t.Logf("poll (group %s): transient describe error, retrying: %v", group, err)
		case len(ds) == 1 && strings.EqualFold(ds[0].State, state) && len(ds[0].Members) >= members:
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("group %s on the %s must reach %s with %d member(s) within %s; last read error: %v", group, c.Name, state, members, timeout, lastErr)
		}
		time.Sleep(time.Second)
	}
}

// coordinatorLoadWait bounds how long an offset read waits for a group
// coordinator that is moving or still loading __consumer_offsets. A freshly
// built cluster creates that topic on its first group request and answers
// COORDINATOR_LOAD_IN_PROGRESS until it has loaded.
const coordinatorLoadWait = 60 * time.Second

// CoordinatorLoading reports whether err only says the group coordinator is
// not ready yet.
func CoordinatorLoading(err error) bool {
	return errors.Is(err, sarama.ErrOffsetsLoadInProgress) ||
		errors.Is(err, sarama.ErrNotCoordinatorForConsumer) ||
		errors.Is(err, sarama.ErrConsumerCoordinatorNotAvailable)
}

// RetryWhileCoordinatorLoads runs read until it succeeds, fails with any other
// error, or coordinatorLoadWait passes; it returns the last error.
func RetryWhileCoordinatorLoads(read func() error) error {
	deadline := time.Now().Add(coordinatorLoadWait)
	for {
		err := read()
		if err == nil || !CoordinatorLoading(err) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(2 * time.Second)
	}
}
