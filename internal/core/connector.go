package core

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"sync"
	"time"

	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/apjs"
	jsruntime "github.com/rmorlok/authproxy/internal/apjs/runtime"
	"github.com/rmorlok/authproxy/internal/aplog"
	"github.com/rmorlok/authproxy/internal/core/iface"
	"github.com/rmorlok/authproxy/internal/database"
	scommon "github.com/rmorlok/authproxy/internal/schema/common"
	cschema "github.com/rmorlok/authproxy/internal/schema/resources/connectors"
	"github.com/rmorlok/authproxy/internal/schema/resources/meta"
	"github.com/rmorlok/authproxy/internal/util"
)

// Connector hydrates a logical connector and one selected definition generation
// with decrypted configuration and compiled JavaScript behavior.
type Connector struct {
	database.ConnectorWithDefinition
	Hash string

	s     *service
	defMu sync.RWMutex
	def   *cschema.ConnectorDefinition

	jsMu     sync.RWMutex
	jsLib    *apjs.Library
	jsLibErr error
	jsLoaded bool

	l *slog.Logger
}

func wrapConnector(c database.ConnectorWithDefinition, s *service) *Connector {
	return &Connector{
		ConnectorWithDefinition: c,
		s:                       s,
		l: aplog.NewBuilder(s.logger).
			WithNamespace(c.Namespace).
			WithConnectorId(c.Id).
			WithConnectorGeneration(c.Generation).
			Build(),
	}
}

// connectorResourceFromDatabase converts a hydrated persistence row into the
// canonical generation-specific Connector resource. The connector lifecycle
// applies to every generation. Only the selected generation's release state
// informs desiredState, so a retired generation retains primary intent.
func connectorResourceFromDatabase(
	c database.ConnectorWithDefinition,
	definition *cschema.ConnectorDefinition,
) *cschema.Connector {
	createdAt := c.CreatedAt
	updatedAt := c.UpdatedAt
	observed := cschema.ConnectorReleaseState(c.GenerationState)
	return &cschema.Connector{
		TypeMeta: meta.NewTypeMeta(cschema.ConnectorKind),
		Metadata: meta.NormalizeObjectMeta(meta.ObjectMeta{
			ID:          c.Id.String(),
			Name:        c.Name,
			Namespace:   c.Namespace,
			Generation:  c.Generation,
			Labels:      maps.Clone(map[string]string(c.Labels)),
			Annotations: maps.Clone(map[string]string(c.Annotations)),
			CreatedAt:   &createdAt,
			UpdatedAt:   &updatedAt,
		}),
		Spec: cschema.ConnectorSpec{
			Release: cschema.ConnectorReleaseSpec{
				DesiredState: cschema.DesiredReleaseStateForObserved(observed),
			},
			Definition: *definition.Clone(),
		},
		Status: &cschema.ConnectorStatus{
			State:   cschema.ConnectorState(c.ConnectorState),
			Release: cschema.ConnectorReleaseStatus{State: observed},
		},
	}
}

func (c *Connector) GetId() apid.ID {
	return c.ConnectorWithDefinition.Id
}

func (c *Connector) GetNamespace() string {
	return c.ConnectorWithDefinition.Namespace
}

func (c *Connector) GetName() scommon.ResourceName {
	return c.ConnectorWithDefinition.Name
}

func (c *Connector) GetGeneration() uint64 {
	return c.ConnectorWithDefinition.Generation
}

// GetConnectorState returns the logical connector lifecycle observed at load time.
func (c *Connector) GetConnectorState() database.ConnectorState {
	return c.ConnectorWithDefinition.ConnectorState
}

// GetGenerationState returns the release state of the selected definition.
func (c *Connector) GetGenerationState() database.ConnectorGenerationState {
	return c.ConnectorWithDefinition.GenerationState
}

func (c *Connector) GetHash() string {
	return util.Must(c.getHash())
}

func (c *Connector) GetDefinition() *cschema.ConnectorDefinition {
	return util.Must(c.getDefinition())
}

func (c *Connector) GetResource() *cschema.Connector {
	return connectorResourceFromDatabase(
		c.ConnectorWithDefinition,
		c.GetDefinition(),
	)
}

func (c *Connector) GetCreatedAt() time.Time {
	return c.ConnectorWithDefinition.CreatedAt
}

func (c *Connector) GetUpdatedAt() time.Time {
	return c.ConnectorWithDefinition.UpdatedAt
}

func (c *Connector) GetLabels() map[string]string {
	return c.ConnectorWithDefinition.Labels
}

func (c *Connector) GetAnnotations() map[string]string {
	return c.ConnectorWithDefinition.Annotations
}

// getDefinition loads the cached definition for callers without a context.
func (c *Connector) getDefinition() (*cschema.ConnectorDefinition, error) {
	return c.getDefinitionWithContext(context.Background())
}

// getDefinitionWithContext decrypts this captured generation's definition on
// first use and caches the decoded value. Decryption observes the caller's
// cancellation; failed or canceled loads leave the cache empty for a later try.
func (c *Connector) getDefinitionWithContext(
	ctx context.Context,
) (*cschema.ConnectorDefinition, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	c.defMu.RLock()
	if c.def != nil {
		defer c.defMu.RUnlock()
		return c.def, nil
	}
	c.defMu.RUnlock()

	c.defMu.Lock()
	defer c.defMu.Unlock()
	if c.def == nil {
		decrypted, err := c.s.encrypt.DecryptString(
			ctx,
			c.ConnectorWithDefinition.EncryptedDefinition,
		)
		if err != nil {
			return nil, err
		}

		var def cschema.ConnectorDefinition
		err = json.Unmarshal([]byte(decrypted), &def)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c.def = &def
	}

	return c.def, nil
}

func (c *Connector) getHash() (string, error) {
	if c.Hash != "" {
		return c.Hash, nil
	}
	definition, err := c.getDefinition()
	if err != nil {
		return "", err
	}
	return meta.SemanticSpecHash(definition)
}

func (c *Connector) setDefinition(def *cschema.ConnectorDefinition) error {
	c.defMu.Lock()
	if def == nil {
		c.defMu.Unlock()
		return fmt.Errorf("connector definition is required")
	}

	storedDefinition := def.Clone()
	jsonBytes, err := meta.CanonicalSpecJSON(storedDefinition)
	if err != nil {
		c.defMu.Unlock()
		return err
	}

	encrypted, err := c.s.encrypt.EncryptStringForEntity(context.Background(), c, string(jsonBytes))
	if err != nil {
		c.defMu.Unlock()
		return err
	}
	c.Hash, err = meta.SemanticSpecHash(storedDefinition)
	if err != nil {
		c.defMu.Unlock()
		return err
	}
	c.ConnectorWithDefinition.EncryptedDefinition = encrypted
	c.def = storedDefinition
	c.defMu.Unlock()

	c.resetJavascriptLibrary()

	return nil
}

// getBoundedJavascriptLibrary loads this generation's helper library after
// checking the raw library and expression against the caller's shared source
// allowance. Every call checks the raw definition, including cache hits and
// whitespace-only libraries whose compiled representation omits the source.
//
// Definition failures retain their causes so callers can make retry decisions;
// authored compile failures return only a safe runtime classification. Parsing
// cannot be interrupted, so caller cancellation is checked again afterward.
func (c *Connector) getBoundedJavascriptLibrary(
	ctx context.Context,
	expression string,
	limits jsruntime.Limits,
) (*apjs.Library, error) {
	if ctx == nil {
		return nil, jsruntime.ErrInvalidInput
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := limits.Validate(); err != nil {
		return nil, err
	}

	def, err := c.getDefinitionWithContext(ctx)
	if contextErr := ctx.Err(); contextErr != nil {
		return nil, fmt.Errorf("load connector definition: %w", contextErr)
	}
	if err != nil {
		return nil, fmt.Errorf("load connector definition: %w", err)
	}
	if err := apjs.CheckCombinedSource(def.Javascript, expression, limits.MaxSourceBytes); err != nil {
		// Limits were validated above; keep runtime failures opaque while
		// sharing the same raw-byte admission as definition validation.
		return nil, jsruntime.ErrLimitExceeded
	}

	// The contextual load populated the immutable captured generation's
	// definition cache. This call can now fail only while compiling the library.
	library, err := c.getJavascriptLibrary()
	if contextErr := ctx.Err(); contextErr != nil {
		return nil, contextErr
	}
	if err != nil {
		return nil, apjs.LibraryCompilationError(err)
	}
	return library, nil
}

// getJavascriptLibrary compiles and caches this generation's helper library
// for legacy callers without source limits. Bounded execution adapters must use
// getBoundedJavascriptLibrary to enforce their combined source allowance first.
func (c *Connector) getJavascriptLibrary() (*apjs.Library, error) {
	c.jsMu.RLock()
	if c.jsLoaded {
		defer c.jsMu.RUnlock()
		return c.jsLib, c.jsLibErr
	}
	c.jsMu.RUnlock()

	def, err := c.getDefinition()
	if err != nil {
		return nil, err
	}
	jsLib, jsLibErr := apjs.CompileLibrary(def.Javascript)

	c.jsMu.Lock()
	defer c.jsMu.Unlock()
	if !c.jsLoaded {
		c.jsLib = jsLib
		c.jsLibErr = jsLibErr
		c.jsLoaded = true
	}

	return c.jsLib, c.jsLibErr
}

func (c *Connector) resetJavascriptLibrary() {
	c.jsMu.Lock()
	defer c.jsMu.Unlock()
	c.jsLib = nil
	c.jsLibErr = nil
	c.jsLoaded = false
}

func (c *Connector) Logger() *slog.Logger {
	return c.l
}

var _ iface.Connector = (*Connector)(nil)
var _ aplog.HasLogger = (*Connector)(nil)
