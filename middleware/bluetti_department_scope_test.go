package middleware

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The public deployment's scheduled department sync posts the snapshot with a
// root access token, so this route must not be session-only.
func TestDepartmentScopeSyncAcceptsAccessTokens(t *testing.T) {
	rule, declared := AccessTokenRouteRule("POST /api/data/department-scope/sync")
	require.True(t, declared)
	assert.Equal(t, accessTokenScopeRule("user:write"), rule)

	debug, declared := AccessTokenRouteRule("GET /api/data/department-scope/debug")
	require.True(t, declared)
	assert.Equal(t, accessTokenSessionRule, debug)
}
