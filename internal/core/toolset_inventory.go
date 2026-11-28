package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/schema/common"
	toolschema "github.com/rmorlok/authproxy/internal/schema/resources/tools"
	toolsetschema "github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
)

// generatedToolNameSuffixLength is how many hex digits of the identity hash end
// a generated Tool's name. Sixty-four bits keeps accidental collisions unlikely
// in one namespace, and a real one fails the whole inventory on name uniqueness.
const generatedToolNameSuffixLength = 16

// compiledToolTemplate is one explicit template that has passed compilation,
// serialized once so every connection stores byte-identical definition text.
type compiledToolTemplate struct {
	key         string
	name        common.ResourceName
	labels      map[string]string
	annotations map[string]string
	description string
	verbs       []string
	plaintext   []byte
	digest      string

	// javascript owns the definition needed to validate initialization with
	// each connection's helpers. HTTP templates need no connection-specific
	// compilation; their symbolic configuration references remain unresolved.
	javascript *toolschema.ToolDefinition
}

// toolSetInstallPlan is a published generation's inventory, ready to prepare
// for a matching connection. It holds no connection-specific or resolved values.
type toolSetInstallPlan struct {
	generation uint64
	templates  []compiledToolTemplate
}

// errToolSetSourceUnsupported means a primary generation has no installable
// explicit source. Membership can still be recorded; nothing can be installed.
var errToolSetSourceUnsupported = errors.New("toolset source cannot be installed")

// newToolSetInstallPlan recompiles a published generation's templates. They
// compiled at publication, but operator limits may have changed since, and an
// inventory must never hold a definition the current server cannot compile.
func newToolSetInstallPlan(
	generation uint64,
	definition *toolsetschema.ToolSetDefinition,
) (*toolSetInstallPlan, error) {
	if definition.Source.Explicit == nil {
		return nil, errToolSetSourceUnsupported
	}

	plan := &toolSetInstallPlan{
		generation: generation,
	}
	for i := range definition.Source.Explicit.Tools {
		template := &definition.Source.Explicit.Tools[i]

		field := fmt.Sprintf("explicit.tools[%d].spec", i)
		if err := compileToolDefinition(&template.Spec, field); err != nil {
			return nil, err
		}

		plaintext, err := json.Marshal(&template.Spec)
		if err != nil {
			return nil, fmt.Errorf("failed to serialize toolset template %q: %w", template.Key, err)
		}

		compiled := compiledToolTemplate{
			key:         template.Key,
			description: template.Spec.Description,
			verbs:       template.Spec.Verbs,
			plaintext:   plaintext,
			digest:      toolDefinitionDigest(plaintext),
		}
		if template.Spec.Javascript != nil {
			compiled.javascript = template.Spec.Clone()
		}
		if template.Metadata != nil {
			compiled.name = template.Metadata.Name
			compiled.labels = template.Metadata.Labels
			compiled.annotations = template.Metadata.Annotations
		}
		plan.templates = append(plan.templates, compiled)
	}

	return plan, nil
}

// generatedToolName builds a readable name from the ToolSet and template names,
// ended by a hash of the Tool's logical identity (ToolSet, connection, source
// key). The hash keeps names unique within a namespace, where several bindings
// install the same templates. Migration keeps an existing default name when
// the target omits a name, or uses a new default if the prior template named it.
func generatedToolName(
	toolSetName common.ResourceName,
	templateName common.ResourceName,
	toolSetId apid.ID,
	connectionId apid.ID,
	sourceKey string,
) common.ResourceName {
	// NUL cannot appear in IDs, so these fields cannot run together ambiguously.
	identity := sha256.Sum256([]byte(toolSetId.String() + "\x00" + connectionId.String() + "\x00" + sourceKey))
	suffix := hex.EncodeToString(identity[:])[:generatedToolNameSuffixLength]

	stem := string(toolSetName)
	if templateName != "" {
		stem += "-" + string(templateName)
	}

	// Truncation can strand a separator, but the suffix still follows it.
	if limit := common.ResourceNameMaxLength - generatedToolNameSuffixLength - 1; len(stem) > limit {
		stem = strings.TrimRight(stem[:limit], "-_.")
	}

	return common.ResourceName(stem + "-" + suffix)
}

// inventoryFor validates JavaScript initialization against the connection's
// pinned helpers, encrypts the plan for its namespace, and pairs each definition
// with its Tool identity. A validation failure returns no candidate, so callers
// cannot install a partial inventory. The IDs are provisional
// because storage resolves retained identities by source key. Encryption stays
// outside the database transaction, and definitions keep their symbolic
// configuration references rather than resolved connection values.
func (s *service) inventoryFor(
	ctx context.Context,
	plan *toolSetInstallPlan,
	logical *database.ToolSet,
	binding *database.ToolSetBinding,
	connection *database.Connection,
) (database.ToolSetInventoryInstall, error) {
	install := database.ToolSetInventoryInstall{
		BindingId:                binding.Id,
		ExpectedEpoch:            binding.Epoch,
		ExpectedSelectorRevision: logical.SelectorRevision,
		Generation:               plan.generation,
		Tools:                    make([]database.PreparedToolSetTool, 0, len(plan.templates)),
	}

	for i := range plan.templates {
		template := &plan.templates[i]

		if template.javascript != nil {
			connector, err := s.validateToolJavaScriptPublication(ctx, template.javascript, connection)
			if err != nil {
				return database.ToolSetInventoryInstall{}, fmt.Errorf("toolset template %q initialization: %w", template.key, err)
			}

			// Keep the connection on the generation used for validation until
			// installation commits. Edits within that generation are accepted,
			// including draft edits and administrative force-state changes.
			expected := database.ConnectorGenerationId{
				Id:         connector.Id,
				Generation: connector.Generation,
			}

			if install.ExpectedConnector != nil &&
				*install.ExpectedConnector != expected {
				return database.ToolSetInventoryInstall{}, database.ErrToolSetInventoryConnectionChanged
			}

			install.ExpectedConnector = &expected
		}

		encrypted, err := s.encrypt.EncryptForNamespace(
			ctx,
			connection.Namespace,
			template.plaintext,
		)
		if err != nil {
			return database.ToolSetInventoryInstall{}, fmt.Errorf("failed to encrypt toolset template %q: %w", template.key, err)
		}

		name := generatedToolName(logical.Name, template.name, logical.Id, connection.Id, template.key)
		prepared := database.PreparedToolSetTool{
			Tool: database.Tool{
				Id:           apid.New(apid.PrefixTool),
				Namespace:    connection.Namespace,
				ConnectionId: connection.Id,
				BindingId:    binding.Id,
				SourceKey:    template.key,
				Description:  template.description,
				Verbs:        template.verbs,
				Labels:       database.Labels(maps.Clone(template.labels)),
				Annotations:  database.Annotations(maps.Clone(template.annotations)),
			},
			EncryptedDefinition: encrypted,
			DefinitionDigest:    template.digest,
		}
		if template.name == "" {
			// Migration decides whether a retained identity keeps its old
			// default or drops the previous generation's explicit name.
			prepared.DefaultName = name
		} else {
			prepared.Tool.Name = name
		}
		install.Tools = append(install.Tools, prepared)
	}

	return install, nil
}
