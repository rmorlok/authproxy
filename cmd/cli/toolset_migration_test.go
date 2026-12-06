package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/cli/apply"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	"github.com/rmorlok/authproxy/internal/schema/resources/connection"
	"github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

const migrationTestTaskToken = "AaB9_NEXT-MiXeD_012"

// migrationTestAck builds the acknowledgement returned by the migration API
// for an exact generation requested by ID.
func migrationTestAck(connectionID, toolSetID apid.ID) schemaapi.ConnectionToolSetGenerationMigrationAction {
	ref := toolsets.NewToolSetReference(toolSetID)
	ref.Generation = 7
	return schemaapi.NewConnectionToolSetGenerationMigrationResponse(
		connection.NewConnectionReference(connectionID),
		schemaapi.ConnectionToolSetGenerationMigrationSpec{ToolSetRef: ref},
		schemaapi.ConnectionToolSetActionStatus{TaskID: migrationTestTaskToken},
	)
}

// TestToolSetMigrateByID sends one signed action with no management read and
// exposes the tracking token in each supported output mode.
func TestToolSetMigrateByID(t *testing.T) {
	id := apid.New(apid.PrefixToolSet)
	connectionID := apid.New(apid.PrefixConnection)
	ack := migrationTestAck(connectionID, id)
	encoded, err := json.Marshal(ack)
	require.NoError(t, err)
	var requests atomic.Int32
	endpoint := toolSetGenerationServer(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/connections/"+connectionID.String()+"/_migrateToolSetGeneration", r.URL.Path)
		assert.Empty(t, r.URL.Query())
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		var request schemaapi.ConnectionToolSetGenerationMigrationAction
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		assert.NoError(t, decoder.Decode(&request))
		assert.NoError(t, request.ValidateRequest(schemaapi.ConnectionToolSetGenerationMigrationActionKind))
		assert.Equal(t, ack.Metadata, request.Metadata)
		assert.Equal(t, ack.Spec, request.Spec)
		fmt.Fprint(w, string(encoded))
	})

	for _, tc := range []struct {
		format, want string
	}{
		{"", ""},
		{"yaml", ""},
		{"name", "task/" + migrationTestTaskToken},
		{"jsonpath={.status.taskId}", migrationTestTaskToken},
		{"go-template={{.status.taskId}}", migrationTestTaskToken},
	} {
		t.Run(tc.format, func(t *testing.T) {
			before := requests.Load()
			args := []string{"migrate", id.String(), "--connection=" + connectionID.String(), "--generation=7"}
			if tc.format != "" {
				args = append(args, "-o", tc.format)
			}
			out, err := runToolRead(t, cmdToolSets(), endpoint, args...)
			require.NoError(t, err)
			require.Equal(t, before+1, requests.Load())

			// Structured formats include the full acknowledgement. Projections
			// preserve the token's spelling.
			switch tc.format {
			case "":
				require.JSONEq(t, string(encoded), out)
			case "yaml":
				var parsed schemaapi.ConnectionToolSetGenerationMigrationAction
				require.NoError(t, yaml.Unmarshal([]byte(out), &parsed))
				require.Equal(t, ack, parsed)
			default:
				require.Equal(t, tc.want, strings.TrimSpace(out))
			}
		})
	}
}

// TestToolSetMigrateByName sends the exact namespaced reference directly so
// an actor with generation permission does not need a separate ToolSet read.
func TestToolSetMigrateByName(t *testing.T) {
	id := apid.New(apid.PrefixToolSet)
	connectionID := apid.New(apid.PrefixConnection)
	ack := migrationTestAck(connectionID, id)
	ack.Spec.ToolSetRef.ID = ""
	ack.Spec.ToolSetRef.Name, ack.Spec.ToolSetRef.Namespace = "inventory", "root.team"
	timeout := int64(schemaapi.ConnectionToolSetMigrationMaxTimeoutSeconds)
	ack.Spec.TimeoutSeconds = &timeout
	var requests atomic.Int32
	endpoint := toolSetGenerationServer(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/connections/"+connectionID.String()+"/_migrateToolSetGeneration", r.URL.Path)
		assert.Empty(t, r.URL.Query())
		var request schemaapi.ConnectionToolSetGenerationMigrationAction
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&request))
		assert.NoError(t, request.ValidateRequest(schemaapi.ConnectionToolSetGenerationMigrationActionKind))
		assert.Equal(t, ack.Metadata, request.Metadata)
		assert.Equal(t, ack.Spec, request.Spec)
		assert.NoError(t, json.NewEncoder(w).Encode(ack))
	})

	// The background deadline remains independent of the client's HTTP deadline.
	out, err := runToolRead(t, cmdToolSets(), endpoint,
		"migrate", "inventory", "-n", "root.team",
		"--connection="+connectionID.String(), "--generation=7", "--timeout-seconds=1800", "--request-timeout=5s")
	require.NoError(t, err)
	require.EqualValues(t, 1, requests.Load())
	encoded, err := json.Marshal(ack)
	require.NoError(t, err)
	require.JSONEq(t, string(encoded), out)
}

// TestToolSetMigrateChecksExactNamespace verifies the ToolSet's namespace
// before submitting a migration by ID.
func TestToolSetMigrateChecksExactNamespace(t *testing.T) {
	id := apid.New(apid.PrefixToolSet)
	connectionID := apid.New(apid.PrefixConnection)
	for _, ns := range []string{"root.team", "root.team.child"} {
		t.Run(ns, func(t *testing.T) {
			ack := migrationTestAck(connectionID, id)
			var requests atomic.Int32
			endpoint := toolSetGenerationServer(t, func(w http.ResponseWriter, r *http.Request) {
				switch requests.Add(1) {
				case 1:
					assert.Equal(t, http.MethodGet, r.Method)
					assert.Equal(t, "/api/v1/toolsets/"+id.String(), r.URL.Path)
					assert.Empty(t, r.URL.Query())
					fmt.Fprint(w, toolSetReadFixture(id, "inventory", ns, 2, "primary"))
				case 2:
					// The verified ID remains the target of the request.
					assert.Equal(t, http.MethodPost, r.Method)
					assert.Equal(t, "/api/v1/connections/"+connectionID.String()+"/_migrateToolSetGeneration", r.URL.Path)
					var request schemaapi.ConnectionToolSetGenerationMigrationAction
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&request))
					assert.Equal(t, ack.Spec, request.Spec)
					assert.NoError(t, json.NewEncoder(w).Encode(ack))
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusInternalServerError)
				}
			})

			out, err := runToolRead(t, cmdToolSets(), endpoint,
				"migrate", id.String(), "--namespace=root.team", "--connection="+connectionID.String(), "--generation=7")
			if ns == "root.team" {
				require.NoError(t, err)
				require.Contains(t, out, migrationTestTaskToken)
				require.EqualValues(t, 2, requests.Load())
			} else {
				// A descendant namespace does not satisfy the exact scope.
				require.Error(t, err)
				require.Empty(t, out)
				require.EqualValues(t, 1, requests.Load())
			}
		})
	}
}

// TestToolSetMigratePreflight rejects invalid flags and output settings before
// a scoped ToolSet read or a migration request can reach the server.
func TestToolSetMigratePreflight(t *testing.T) {
	id := apid.New(apid.PrefixToolSet).String()
	connectionID := apid.New(apid.PrefixConnection).String()
	endpoint := toolSetGenerationServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusInternalServerError)
	})
	target := []string{"migrate", id, "-n", "root.team", "--connection=" + connectionID, "--generation=7"}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"missing connection", []string{"migrate", id, "--generation=7"}},
		{"name without a namespace", []string{"migrate", "inventory", "--connection=" + connectionID, "--generation=7"}},
		{"missing generation", []string{"migrate", id, "--connection=" + connectionID}},
		{"namespace matcher", append(target, "--namespace=root.**")},
		{"wrong connection ID kind", append(target, "--connection="+id)},
		{"zero generation", append(target, "--generation=0")},
		{"generation exceeds signed range", append(target, "--generation=9223372036854775808")},
		{"explicit zero timeout", append(target, "--timeout-seconds=0")},
		{"timeout over maximum", append(target, "--timeout-seconds=1801")},
		{"negative request timeout", append(target, "--request-timeout=-1s")},
		{"invalid template", append(target, "-o", "go-template={{")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runToolRead(t, cmdToolSets(), endpoint, tc.args...)
			require.Error(t, err)
			require.Empty(t, out)
		})
	}
}

// TestToolSetMigrateDoesNotReplay checks failures before and after acceptance.
// An HTTP error or unusable acknowledgement must leave stdout empty.
func TestToolSetMigrateDoesNotReplay(t *testing.T) {
	id := apid.New(apid.PrefixToolSet)
	connectionID := apid.New(apid.PrefixConnection)
	requestArgs := func() []string {
		return []string{"migrate", id.String(), "--connection=" + connectionID.String(), "--generation=7"}
	}
	for _, tc := range []struct {
		name   string
		status int
		change func(*schemaapi.ConnectionToolSetGenerationMigrationAction)
	}{
		{"forbidden", http.StatusForbidden, nil},
		{"binding not found", http.StatusNotFound, nil},
		{"already running", http.StatusConflict, nil},
		{"missing token", http.StatusOK, func(a *schemaapi.ConnectionToolSetGenerationMigrationAction) { a.Status.TaskID = "" }},
		{"wrong generation", http.StatusOK, func(a *schemaapi.ConnectionToolSetGenerationMigrationAction) { a.Spec.ToolSetRef.Generation++ }},
		{"wrong ToolSet", http.StatusOK, func(a *schemaapi.ConnectionToolSetGenerationMigrationAction) {
			a.Spec.ToolSetRef.ID = apid.New(apid.PrefixToolSet).String()
		}},
		{"wrong connection", http.StatusOK, func(a *schemaapi.ConnectionToolSetGenerationMigrationAction) {
			a.Metadata.Target.ID = apid.New(apid.PrefixConnection).String()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			endpoint := toolSetGenerationServer(t, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/api/v1/connections/"+connectionID.String()+"/_migrateToolSetGeneration", r.URL.Path)
				w.WriteHeader(tc.status)
				if tc.change != nil {
					ack := migrationTestAck(connectionID, id)
					tc.change(&ack)
					assert.NoError(t, json.NewEncoder(w).Encode(ack))
				}
			})

			out, err := runToolRead(t, cmdToolSets(), endpoint, requestArgs()...)
			require.Error(t, err)
			if tc.status >= 400 {
				var apiErr *apply.APIError
				require.ErrorAs(t, err, &apiErr)
				require.Equal(t, tc.status, apiErr.StatusCode)
			}
			require.Empty(t, out)
			require.EqualValues(t, 1, requests.Load())
		})
	}

	// A broken stdout reports the failure after the server accepted the task.
	t.Run("output failure after acknowledgement", func(t *testing.T) {
		var requests atomic.Int32
		endpoint := toolSetGenerationServer(t, func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			assert.Equal(t, http.MethodPost, r.Method)
			assert.NoError(t, json.NewEncoder(w).Encode(migrationTestAck(connectionID, id)))
		})
		cmd := cmdToolSets()
		cmd.SetOut(applyFailWriter{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs(append(requestArgs(), executionArgs(t, endpoint)[3:]...))

		require.ErrorContains(t, cmd.Execute(), "output unavailable")
		require.EqualValues(t, 1, requests.Load())
	})
}
