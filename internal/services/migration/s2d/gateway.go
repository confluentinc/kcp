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
