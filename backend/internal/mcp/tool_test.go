package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRequiresAnyOf(t *testing.T) {
	t.Parallel()

	t.Run("panics when empty", func(t *testing.T) {
		require.Panics(t, func() {
			RequiresAnyOf()
		})
	})

	t.Run("admits any listed permission and refuses others", func(t *testing.T) {
		policy := RequiresAnyOf(PermissionCRMRead, PermissionCallsRead)
		assert.True(t, policy.admits([]Permission{PermissionCRMRead}))
		assert.True(t, policy.admits([]Permission{PermissionCallsRead}))
		assert.True(t, policy.admits([]Permission{PermissionCRMRead, PermissionCallsRead}))
		assert.False(t, policy.admits(nil))
		assert.False(t, policy.admits([]Permission{PermissionResearchSubmit}))
	})

	t.Run("write tool with RequiresAnyOf is not batchable", func(t *testing.T) {
		type input struct{ WriteCall }
		tool := Write("multi", "Test.", RequiresAnyOf(PermissionCRMWrite, PermissionResearchSubmit), false,
			func(context.Context, WriteEnv, input) (struct{}, error) { return struct{}{}, nil })
		assert.False(t, tool.batchable())
	})
}

func TestReadEnvHas(t *testing.T) {
	t.Parallel()
	env := ReadEnv{permissions: []Permission{PermissionCRMRead}}
	assert.True(t, env.Has(PermissionCRMRead))
	assert.False(t, env.Has(PermissionCallsRead))
}
