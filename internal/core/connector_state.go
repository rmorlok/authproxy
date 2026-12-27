package core

import (
	"context"

	"github.com/rmorlok/authproxy/internal/database"
)

// SetGenerationState persists the release transition and reloads this generation
// with the lifecycle computed from all live generations. A refresh error can
// follow a committed write, so retrying the same transition must be safe.
func (c *Connector) SetGenerationState(
	ctx context.Context,
	state database.ConnectorGenerationState,
) error {
	c.l.Debug(
		"setting connector generation state",
		"current_memory_state", c.GetGenerationState(),
		"to_state", state,
	)
	if err := c.s.db.SetConnectorGenerationState(ctx, c.Id, c.Generation, state); err != nil {
		return err
	}

	// Another generation may still be primary or draft. Read the joined row
	// once to report the stored lifecycle, release and timestamps together.
	stored, err := c.s.db.GetConnectorGeneration(ctx, c.Id, c.Generation)
	if err != nil {
		return mapDatabaseError(err)
	}

	// A concurrent draft edit can change the definition. Reuse the existing
	// decrypted value and compiled helpers for an ordinary release transition.
	c.defMu.Lock()
	defer c.defMu.Unlock()
	if stored.EncryptedDefinition != c.EncryptedDefinition {
		def, err := wrapConnector(*stored, c.s).getDefinitionWithContext(ctx)
		if err != nil {
			return err
		}
		c.def = def
		c.Hash = ""
		c.resetJavascriptLibrary()
	}
	c.ConnectorWithDefinition = *stored
	return nil
}
