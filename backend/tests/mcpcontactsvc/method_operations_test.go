//go:build integration_testdb

package mcpcontactsvc

import (
	"context"
	"strings"
	"testing"
	"time"

	"personal-crm/backend/internal/db"
	"personal-crm/backend/internal/repository"
	"personal-crm/backend/internal/service"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// methodOfType returns the contact's one method of the type.
func methodOfType(t *testing.T, c *repository.Contact, methodType string) repository.ContactMethod {
	t.Helper()
	for _, m := range c.Methods {
		if m.Type == methodType {
			return m
		}
	}
	t.Fatalf("contact has no %s method", methodType)
	return repository.ContactMethod{}
}

func TestApplyOperationsTx(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	methods := service.NewContactMethodService(f.h.Database(), nil, nil)

	t.Run("a change of a method's value returns its stored value as previous", func(t *testing.T) {
		// TODO: cite MCP-027.previous-from-service with a spec marker once spec/mcp.yaml marks it current.
		c := f.seed(t)
		email := methodOfType(t, c, "email")
		next := "next-" + uuid.NewString()[:8] + "@example.test"

		f.inTx(t, func(tx pgx.Tx) {
			_, overwrites, err := methods.ApplyOperationsTx(f.ctx, tx, c.ID, []service.ContactMethodOperation{
				{Op: service.MethodOpUpdate, MethodID: &email.ID, Type: "email", Value: next},
			})
			require.NoError(t, err)
			require.Equal(t, []service.MethodOverwrite{{MethodID: email.ID, Field: "value", Previous: email.Value, Current: next}}, overwrites)
		})

		require.Equal(t, next, methodOfType(t, f.contact(t, c.ID), "email").Value)
	})

	t.Run("making a method primary returns is_primary overwrites for it and the method it demotes", func(t *testing.T) {
		c := f.seed(t)
		email, phone := methodOfType(t, c, "email"), methodOfType(t, c, "phone")
		require.True(t, email.IsPrimary)

		f.inTx(t, func(tx pgx.Tx) {
			_, overwrites, err := methods.ApplyOperationsTx(f.ctx, tx, c.ID, []service.ContactMethodOperation{
				{Op: service.MethodOpSetPrimary, MethodID: &phone.ID},
			})
			require.NoError(t, err)
			require.ElementsMatch(t, []service.MethodOverwrite{
				{MethodID: phone.ID, Field: "is_primary", Previous: false, Current: true},
				{MethodID: email.ID, Field: "is_primary", Previous: true, Current: false},
			}, overwrites)
		})

		after := f.contact(t, c.ID)
		require.True(t, methodOfType(t, after, "phone").IsPrimary)
		require.False(t, methodOfType(t, after, "email").IsPrimary)
	})

	t.Run("an add of a new value without primary stores it and overwrites nothing", func(t *testing.T) {
		c := f.seed(t)
		email := methodOfType(t, c, "email")
		handle := "h" + uuid.NewString()[:8]

		f.inTx(t, func(tx pgx.Tx) {
			result, overwrites, err := methods.ApplyOperationsTx(f.ctx, tx, c.ID, []service.ContactMethodOperation{
				{Op: service.MethodOpAdd, Type: "telegram", Value: handle},
			})
			require.NoError(t, err)
			require.Equal(t, service.MethodOutcomeCreated, result.Results[0].Outcome)
			require.Empty(t, overwrites)
		})

		after := f.contact(t, c.ID)
		require.Len(t, after.Methods, len(c.Methods)+1)
		require.Equal(t, handle, methodOfType(t, after, "telegram").Value)
		require.NotNil(t, after.PrimaryMethod)
		require.Equal(t, email.ID, after.PrimaryMethod.ID)
	})

	t.Run("an add asking for primary returns the is_primary overwrite of the method it demotes", func(t *testing.T) {
		c := f.seed(t)
		email := methodOfType(t, c, "email")
		handle := "h" + uuid.NewString()[:8]

		f.inTx(t, func(tx pgx.Tx) {
			result, overwrites, err := methods.ApplyOperationsTx(f.ctx, tx, c.ID, []service.ContactMethodOperation{
				{Op: service.MethodOpAdd, Type: "telegram", Value: handle, IsPrimary: ptr(true)},
			})
			require.NoError(t, err)
			require.True(t, result.Results[0].Method.IsPrimary)
			require.Equal(t, []service.MethodOverwrite{{MethodID: email.ID, Field: "is_primary", Previous: true, Current: false}}, overwrites)
		})
	})

	t.Run("an add without primary of an existing normalized value matches it and writes nothing", func(t *testing.T) {
		c := f.seed(t)
		email := methodOfType(t, c, "email")

		f.inTx(t, func(tx pgx.Tx) {
			result, overwrites, err := methods.ApplyOperationsTx(f.ctx, tx, c.ID, []service.ContactMethodOperation{
				{Op: service.MethodOpAdd, Type: "email", Value: strings.ToUpper(email.Value)},
			})
			require.NoError(t, err)
			require.Equal(t, service.MethodOutcomeMatchedExisting, result.Results[0].Outcome)
			require.Equal(t, email.ID, result.Results[0].MethodID)
			require.Empty(t, overwrites)
		})

		after := f.contact(t, c.ID)
		require.Len(t, after.Methods, len(c.Methods))
		require.Equal(t, email.Value, methodOfType(t, after, "email").Value)
	})

	t.Run("another transaction updates a method the open transaction left unchanged without waiting", func(t *testing.T) {
		c := f.seed(t)
		email, phone := methodOfType(t, c, "email"), methodOfType(t, c, "phone")

		tx, err := f.h.Database().Pool.Begin(f.ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(f.ctx) }()
		_, _, err = methods.ApplyOperationsTx(f.ctx, tx, c.ID, []service.ContactMethodOperation{
			{Op: service.MethodOpUpdate, MethodID: &email.ID, Type: "email", Value: "open-" + uuid.NewString()[:8] + "@example.test"},
		})
		require.NoError(t, err)

		// A wait on a lock the open transaction holds ends at the deadline.
		other, cancel := context.WithTimeout(f.ctx, 3*time.Second)
		defer cancel()
		_, err = methods.ApplyOperations(other, c.ID, []service.ContactMethodOperation{
			{Op: service.MethodOpUpdate, MethodID: &phone.ID, Type: "phone", Value: "+1 555 0199"},
		})
		require.NoError(t, err)
		require.NoError(t, tx.Commit(f.ctx))
	})

	t.Run("a primary change that waits on a case-only edit of the demoted method returns only the is_primary overwrites", func(t *testing.T) {
		// Regression: the overwrites once compared the locked rows with the
		// values the operations asked for, so the promotion reported the edit
		// committed while it waited as a value change back to the old spelling.
		c := f.seed(t)
		email, phone := methodOfType(t, c, "email"), methodOfType(t, c, "phone")
		respelled := strings.ToUpper(email.Value)

		edit, err := f.h.Database().Pool.Begin(f.ctx)
		require.NoError(t, err)
		defer func() { _ = edit.Rollback(f.ctx) }()
		_, _, err = methods.ApplyOperationsTx(f.ctx, edit, c.ID, []service.ContactMethodOperation{
			{Op: service.MethodOpUpdate, MethodID: &email.ID, Type: "email", Value: respelled},
		})
		require.NoError(t, err)

		promote, err := f.h.Database().Pool.Begin(f.ctx)
		require.NoError(t, err)
		defer func() { _ = promote.Rollback(f.ctx) }()
		var promotePID int32
		require.NoError(t, promote.QueryRow(f.ctx, "SELECT pg_backend_pid()").Scan(&promotePID))

		type outcome struct {
			overwrites []service.MethodOverwrite
			err        error
		}
		done := make(chan outcome, 1)
		go func() {
			_, overwrites, err := methods.ApplyOperationsTx(f.ctx, promote, c.ID, []service.ContactMethodOperation{
				{Op: service.MethodOpSetPrimary, MethodID: &phone.ID},
			})
			done <- outcome{overwrites, err}
		}()

		require.Eventually(t, func() bool {
			var waiting bool
			err := f.h.Database().Pool.QueryRow(f.ctx,
				"SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE pid = $1 AND wait_event_type = 'Lock')", promotePID).Scan(&waiting)
			return err == nil && waiting
		}, 5*time.Second, 20*time.Millisecond, "the promotion must wait on the edit's row lock")
		require.NoError(t, edit.Commit(f.ctx))

		got := <-done
		require.NoError(t, got.err)
		require.NoError(t, promote.Commit(f.ctx))
		require.ElementsMatch(t, []service.MethodOverwrite{
			{MethodID: phone.ID, Field: "is_primary", Previous: false, Current: true},
			{MethodID: email.ID, Field: "is_primary", Previous: true, Current: false},
		}, got.overwrites)

		after := f.contact(t, c.ID)
		require.Equal(t, respelled, methodOfType(t, after, "email").Value)
		require.True(t, methodOfType(t, after, "phone").IsPrimary)
	})

	t.Run("a type change that waits on a case-only edit returns the edited value as previous", func(t *testing.T) {
		// Regression: a type-only update once took no lock before the apply,
		// so the reinsert restored the spelling read before the edit committed
		// and returned no overwrite for the value it replaced.
		c := f.seed(t)
		email := methodOfType(t, c, "email")
		respelled := strings.ToUpper(email.Value)

		edit, err := f.h.Database().Pool.Begin(f.ctx)
		require.NoError(t, err)
		defer func() { _ = edit.Rollback(f.ctx) }()
		_, _, err = methods.ApplyOperationsTx(f.ctx, edit, c.ID, []service.ContactMethodOperation{
			{Op: service.MethodOpUpdate, MethodID: &email.ID, Type: "email", Value: respelled},
		})
		require.NoError(t, err)

		retype, err := f.h.Database().Pool.Begin(f.ctx)
		require.NoError(t, err)
		defer func() { _ = retype.Rollback(f.ctx) }()
		var retypePID int32
		require.NoError(t, retype.QueryRow(f.ctx, "SELECT pg_backend_pid()").Scan(&retypePID))

		type outcome struct {
			overwrites []service.MethodOverwrite
			err        error
		}
		done := make(chan outcome, 1)
		go func() {
			_, overwrites, err := methods.ApplyOperationsTx(f.ctx, retype, c.ID, []service.ContactMethodOperation{
				{Op: service.MethodOpUpdate, MethodID: &email.ID, Type: "gchat", Value: email.Value},
			})
			done <- outcome{overwrites, err}
		}()

		require.Eventually(t, func() bool {
			var waiting bool
			err := f.h.Database().Pool.QueryRow(f.ctx,
				"SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE pid = $1 AND wait_event_type = 'Lock')", retypePID).Scan(&waiting)
			return err == nil && waiting
		}, 5*time.Second, 20*time.Millisecond, "the type change must wait on the edit's row lock")
		require.NoError(t, edit.Commit(f.ctx))

		got := <-done
		require.NoError(t, got.err)
		require.NoError(t, retype.Commit(f.ctx))
		require.Equal(t, []service.MethodOverwrite{
			{MethodID: email.ID, Field: "value", Previous: respelled, Current: email.Value},
		}, got.overwrites)
	})

	t.Run("an update giving two methods one normalized value returns ErrInvalidOperations and writes nothing", func(t *testing.T) {
		c := f.seed(t)
		email := methodOfType(t, c, "email")
		second := "second-" + uuid.NewString()[:8] + "@example.test"
		_, err := methods.ApplyOperations(f.ctx, c.ID, []service.ContactMethodOperation{{Op: service.MethodOpAdd, Type: "email", Value: second}})
		require.NoError(t, err)
		before := f.contact(t, c.ID)

		tx, err := f.h.Database().Pool.Begin(f.ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(f.ctx) }()
		_, _, err = methods.ApplyOperationsTx(f.ctx, tx, c.ID, []service.ContactMethodOperation{
			{Op: service.MethodOpUpdate, MethodID: &email.ID, Type: "email", Value: strings.ToUpper(second)},
		})
		require.ErrorIs(t, err, service.ErrInvalidOperations)

		inTx, err := repository.NewContactMethodRepository(db.New(tx)).ListContactMethodsByContact(f.ctx, c.ID)
		require.NoError(t, err)
		require.ElementsMatch(t, before.Methods, inTx)
	})

	t.Run("an add of a value over the REST limit returns ErrInvalidOperations and writes nothing", func(t *testing.T) {
		c := f.seed(t)
		tooLong := strings.Repeat("h", service.MaxContactMethodValueLength+1)

		tx, err := f.h.Database().Pool.Begin(f.ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(f.ctx) }()
		_, _, err = methods.ApplyOperationsTx(f.ctx, tx, c.ID, []service.ContactMethodOperation{
			{Op: service.MethodOpAdd, Type: "telegram", Value: tooLong},
		})
		require.ErrorIs(t, err, service.ErrInvalidOperations)

		inTx, err := repository.NewContactMethodRepository(db.New(tx)).ListContactMethodsByContact(f.ctx, c.ID)
		require.NoError(t, err)
		require.ElementsMatch(t, c.Methods, inTx)
	})

	t.Run("a value committed through ApplyOperations before the call is the previous value", func(t *testing.T) {
		// TODO: cite MCP-027.previous-from-service with a spec marker once spec/mcp.yaml marks it current.
		c := f.seed(t)
		email := methodOfType(t, c, "email")
		guiValue := "gui-" + uuid.NewString()[:8] + "@example.test"
		_, err := methods.ApplyOperations(f.ctx, c.ID, []service.ContactMethodOperation{
			{Op: service.MethodOpUpdate, MethodID: &email.ID, Type: "email", Value: guiValue},
		})
		require.NoError(t, err)

		agentValue := "agent-" + uuid.NewString()[:8] + "@example.test"
		f.inTx(t, func(tx pgx.Tx) {
			_, overwrites, err := methods.ApplyOperationsTx(f.ctx, tx, c.ID, []service.ContactMethodOperation{
				{Op: service.MethodOpUpdate, MethodID: &email.ID, Type: "email", Value: agentValue},
			})
			require.NoError(t, err)
			require.Equal(t, []service.MethodOverwrite{{MethodID: email.ID, Field: "value", Previous: guiValue, Current: agentValue}}, overwrites)
		})
	})

	t.Run("an id naming no live contact returns ApplyOperations' error", func(t *testing.T) {
		deleted := f.seed(t)
		require.NoError(t, f.h.SoftDeleteSeededContact(f.ctx, deleted.ID))
		ops := []service.ContactMethodOperation{{Op: service.MethodOpAdd, Type: "telegram", Value: "h" + uuid.NewString()[:8]}}

		_, wantErr := methods.ApplyOperations(f.ctx, deleted.ID, ops)
		require.ErrorIs(t, wantErr, service.ErrContactNotFound)

		tx, err := f.h.Database().Pool.Begin(f.ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(f.ctx) }()
		_, _, err = methods.ApplyOperationsTx(f.ctx, tx, deleted.ID, ops)
		require.ErrorIs(t, err, service.ErrContactNotFound)
	})
}
