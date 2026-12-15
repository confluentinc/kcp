package gateway

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// probeGuardMessage is why a direct probeGatewayConfig use fails the build.
const probeGuardMessage = "probeGatewayConfig must only be called from k8sConfigProber: a direct call bypasses " +
	"the per-request-timeout verdict (probeVerdict), so one slow pod would abandon the whole check. " +
	"Use k8sConfigProber (or newConfigProber in tests)."

// TestProbeGatewayConfigOnlyViaK8sConfigProber keeps every gateway /config
// probe behind k8sConfigProber. A probe built any other way can turn a single
// pod's per-request timeout into the end of the whole check, which is the bug
// that made rolling-gateway confirmations fail while every pod had converged.
func TestProbeGatewayConfigOnlyViaK8sConfigProber(t *testing.T) {
	const target, allowed = "probeGatewayConfig", "k8sConfigProber"

	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	require.NoError(t, err)

	var offenders []string
	allowedUses := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		require.NoError(t, err)
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil || fn.Name.Name == target {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				id, ok := n.(*ast.Ident)
				if !ok || id.Name != target {
					return true
				}
				if fn.Name.Name == allowed {
					allowedUses++
					return true
				}
				pos := fset.Position(id.Pos())
				offenders = append(offenders, fmt.Sprintf("%s:%d in %s", pos.Filename, pos.Line, fn.Name.Name))
				return true
			})
		}
	}
	sort.Strings(offenders)

	require.Emptyf(t, offenders, "%s\noffending uses:\n  %s", probeGuardMessage, strings.Join(offenders, "\n  "))
	require.Positivef(t, allowedUses, "found no use of %s inside %s: the guard would pass by finding nothing (was either renamed?)", target, allowed)
}
