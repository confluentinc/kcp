package s2d

import (
	"github.com/confluentinc/kcp/internal/services/gateway"
	"github.com/confluentinc/kcp/internal/services/migration/migrun"
)

// The convert replaces config.Route whole with the canonical dynamic route, and its restore replaces it whole
// with the start-of-run static route: a field patch cannot swap a static route's single domain for a dynamic
// route's domains and routing, or back. Each change yields the route patch a write applies and the whole CR
// the gateway capability check inspects.
func convertChange(config *migrun.MigrationConfig) gateway.RouteChange {
	return gateway.RouteChange{Edit: gateway.EditRoute, Artifact: []byte(config.SwitchoverYAML)}
}

func restoreChange(config *migrun.MigrationConfig) gateway.RouteChange {
	return gateway.RouteChange{Edit: gateway.EditRoute, Artifact: []byte(config.RestoreRouteYAML)}
}

// A run that moves consumer groups fences the static route with kcp's route-level fence, as AAO does, and its
// unfence replaces the route whole with the start-of-run static route without a fence: a field patch cannot
// remove the fence.
func fenceChange(config *migrun.MigrationConfig) gateway.RouteChange {
	return gateway.RouteChange{Edit: gateway.EditRouteFence, Artifact: []byte(config.FenceYAML)}
}

func unfenceChange(config *migrun.MigrationConfig) gateway.RouteChange {
	return gateway.RouteChange{Edit: gateway.EditRoute, Artifact: []byte(config.RollbackFenceYAML)}
}
