package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/schema/api"
	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/rmorlok/authproxy/internal/util"
	"github.com/stretchr/testify/require"
)

// newResultFileFixture provides exact JSON values and duplicate rich block
// types so tests can check the file bytes and its compact manifest separately.
func newResultFileFixture(t *testing.T) *api.ToolResult {
	t.Helper()
	result := &api.ToolResult{
		ToolID:            apid.New(apid.PrefixTool).String(),
		Revision:          7,
		InvocationID:      apid.New(apid.PrefixToolInvocation).String(),
		StructuredContent: common.RawJSON(`{"count":9007199254740993,"decimal":0.1234567890123456789,"value":null}`),
		Content: []api.ToolContentBlock{
			{Type: api.ToolContentTypeText, Text: util.ToPtr("private-result-text")},
			{Type: api.ToolContentTypeImage, Data: util.ToPtr("aGk="), MIMEType: "image/png"},
			{Type: api.ToolContentTypeText, Text: util.ToPtr("another-text")},
		},
		Metadata: api.ToolResultMetadata{ConnectionID: apid.New(apid.PrefixConnection).String()},
		IsError:  true,
		Error:    &api.ToolResultError{Code: "partial", Message: "private-result-detail", Details: common.RawJSON(`null`), ExecutionState: api.ToolExecutionStateMayHaveExecuted},
		Provider: common.RawJSON(`{"requestId":"private-provider-id"}`),
	}
	require.NoError(t, result.Validate(nil))
	return result
}

// requirePrivateResultFile verifies regular-file identity and owner-only
// permissions on systems exposing POSIX permission bits.
func requirePrivateResultFile(t *testing.T, path string) {
	t.Helper()
	info, err := os.Lstat(path)
	require.NoError(t, err)
	require.True(t, info.Mode().IsRegular())
	if runtime.GOOS != "windows" {
		require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	}
}

// TestResultFileWrite reserves a private new destination before the result
// exists, then writes the entire result and publishes only summary metadata.
func TestResultFileWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "result.json")
	r, err := reserveResultFile(path, false)
	require.NoError(t, err)
	t.Cleanup(r.Close)
	requirePrivateResultFile(t, path)
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Zero(t, info.Size())

	// Another invocation cannot reserve the same destination without explicit
	// overwrite even while the first invocation has yet to produce a result.
	_, err = reserveResultFile(path, false)
	require.ErrorContains(t, err, "already exists")
	result := newResultFileFixture(t)
	manifest, err := r.Write(result)
	require.NoError(t, err)
	r.Close()

	// The complete typed result is stored without rounding JSON numbers or
	// dropping rich content, errors, provider metadata, or explicit nulls.
	requirePrivateResultFile(t, path)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	expected, err := json.Marshal(result)
	require.NoError(t, err)
	require.Equal(t, append(expected, '\n'), data)
	require.Contains(t, string(data), "9007199254740993")
	require.Contains(t, string(data), "0.1234567890123456789")
	require.Equal(t, resultFileManifest{
		Path: path, Bytes: int64(len(data)), ToolID: result.ToolID,
		Revision: result.Revision, InvocationID: result.InvocationID, IsError: true,
		ContentTypes: []api.ToolContentType{api.ToolContentTypeText, api.ToolContentTypeImage},
	}, manifest)
	manifestJSON, err := json.Marshal(manifest)
	require.NoError(t, err)
	require.NotContains(t, string(manifestJSON), "private-")
	require.NotContains(t, string(manifestJSON), "aGk=")

	// The reservation is consumed by Write and cannot install another result.
	_, err = r.Write(result)
	require.Error(t, err)
	unchanged, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, data, unchanged)
}

// TestResultFileOverwrite preserves the old result until a fully written
// replacement is ready and installs it with fresh private permissions.
func TestResultFileOverwrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "result.json")
	require.NoError(t, os.WriteFile(path, []byte("old result"), 0644))
	require.NoError(t, os.Chmod(path, 0644))
	result := newResultFileFixture(t)
	result.Content = []api.ToolContentBlock{}

	// Ordinary reservation cannot replace an existing output.
	_, err := reserveResultFile(path, false)
	require.ErrorContains(t, err, "--overwrite")

	// Abandoning a reservation leaves the complete old result in place.
	r, err := reserveResultFile(path, true)
	require.NoError(t, err)
	t.Cleanup(r.Close)
	require.NotEqual(t, path, r.writePath)
	requirePrivateResultFile(t, r.writePath)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "old result", string(data))
	staged := r.writePath
	r.Close()
	_, err = os.Lstat(staged)
	require.ErrorIs(t, err, os.ErrNotExist)

	// A later invocation with a valid result replaces the old file atomically
	// and does not leave staging files beside the destination.
	r, err = reserveResultFile(path, true)
	require.NoError(t, err)
	t.Cleanup(r.Close)
	manifest, err := r.Write(result)
	require.NoError(t, err)
	r.Close()
	requirePrivateResultFile(t, path)
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	expected, err := json.Marshal(result)
	require.NoError(t, err)
	require.Equal(t, append(expected, '\n'), data)
	require.Equal(t, int64(len(data)), manifest.Bytes)
	require.NotNil(t, manifest.ContentTypes)
	require.Empty(t, manifest.ContentTypes)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

// TestResultFileOverwriteSymlinkedDirectory verifies that the staging file
// uses the destination's filesystem directory even with a symlink and .. in
// the caller's path.
func TestResultFileOverwriteSymlinkedDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires permissions on Windows")
	}
	dir := t.TempDir()
	actualDir := filepath.Join(dir, "actual")
	require.NoError(t, os.MkdirAll(filepath.Join(actualDir, "child"), 0700))
	require.NoError(t, os.Symlink(filepath.Join(actualDir, "child"), filepath.Join(dir, "link")))
	actualPath := filepath.Join(actualDir, "result.json")
	require.NoError(t, os.WriteFile(actualPath, []byte("old result"), 0600))

	// Keep the literal path with .. because lexical normalization would point
	// to the parent of the symlink instead of the parent of its target.
	path := dir + "/link/../result.json"
	r, err := reserveResultFile(path, true)
	require.NoError(t, err)
	t.Cleanup(r.Close)
	entries, err := os.ReadDir(actualDir)
	require.NoError(t, err)
	require.Len(t, entries, 3) // child directory, old result, and staging file

	result := newResultFileFixture(t)
	manifest, err := r.Write(result)
	require.NoError(t, err)
	require.Equal(t, path, manifest.Path)
	data, err := os.ReadFile(actualPath)
	require.NoError(t, err)
	expected, err := json.Marshal(result)
	require.NoError(t, err)
	require.Equal(t, append(expected, '\n'), data)
	entries, err = os.ReadDir(actualDir)
	require.NoError(t, err)
	require.Len(t, entries, 2)
}

// TestResultFileReservationErrors checks local path rejection and protects
// existing regular files and symlink targets from an overwrite.
func TestResultFileReservationErrors(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "existing.json")
	require.NoError(t, os.WriteFile(target, []byte("original"), 0600))

	for _, path := range []string{"", dir, filepath.Join(dir, "missing-directory", "private-path")} {
		// Invalid paths fail before any invocation can begin, without leaking
		// an underlying filesystem error containing the supplied path.
		_, err := reserveResultFile(path, true)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "private-path")
	}

	// Both live and dangling symlinks must be refused, including overwrite.
	if runtime.GOOS == "windows" {
		return
	}
	for _, destination := range []string{target, filepath.Join(dir, "missing-target.json")} {
		link := filepath.Join(dir, "link.json")
		require.NoError(t, os.Symlink(destination, link))
		for _, overwrite := range []bool{false, true} {
			_, err := reserveResultFile(link, overwrite)
			require.Error(t, err)
		}
		info, err := os.Lstat(link)
		require.NoError(t, err)
		require.NotZero(t, info.Mode()&os.ModeSymlink)
		require.NoError(t, os.Remove(link))
	}
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "original", string(data))
}

// TestResultFileFailedWrite cleans unused or failed reservations while
// retaining previous output during an unsuccessful explicit overwrite.
func TestResultFileFailedWrite(t *testing.T) {
	for _, overwrite := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "result.json")
		if overwrite {
			require.NoError(t, os.WriteFile(path, []byte("previous"), 0600))
		}

		// Abandon before invoking, then reserve the same output again.
		r, err := reserveResultFile(path, overwrite)
		require.NoError(t, err)
		staged := r.writePath
		r.Close()
		_, err = os.Stat(staged)
		require.ErrorIs(t, err, os.ErrNotExist)
		r, err = reserveResultFile(path, overwrite)
		require.NoError(t, err)
		t.Cleanup(r.Close)
		staged = r.writePath

		// An invalid result cannot be encoded and must not leave a partial file
		// or include payload data in its error diagnostic.
		result := newResultFileFixture(t)
		result.StructuredContent = common.RawJSON(`{"private-result":`)
		_, err = r.Write(result)
		require.ErrorContains(t, err, "cannot encode result file")
		require.NotContains(t, err.Error(), "private-result")
		_, err = os.Stat(staged)
		require.ErrorIs(t, err, os.ErrNotExist)
		if overwrite {
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, "previous", string(data))
		}
	}

	// A closed descriptor simulates failure of a previously reserved output
	// after invocation. The error leaves no empty reservation behind.
	path := filepath.Join(t.TempDir(), "result.json")
	r, err := reserveResultFile(path, false)
	require.NoError(t, err)
	t.Cleanup(r.Close)
	require.NoError(t, r.file.Close())
	_, err = r.Write(newResultFileFixture(t))
	require.ErrorContains(t, err, "cannot write")
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
}

// TestResultFileReplacedDestination rejects output if another writer replaces
// the destination during an invocation. Cleanup also preserves the other file.
func TestResultFileReplacedDestination(t *testing.T) {
	for _, overwrite := range []bool{false, true} {
		dir := t.TempDir()
		path := filepath.Join(dir, "result.json")
		if overwrite {
			require.NoError(t, os.WriteFile(path, []byte("previous"), 0600))
		}

		// Simulate another writer replacing the path while the invocation runs.
		r, err := reserveResultFile(path, overwrite)
		require.NoError(t, err)
		t.Cleanup(r.Close)
		moved := filepath.Join(dir, "moved.json")
		require.NoError(t, os.Rename(path, moved))
		require.NoError(t, os.WriteFile(path, []byte("replacement"), 0600))

		// Neither publication nor cleanup may modify the replaced path or the
		// moved reservation. The staged result, if any, is discarded.
		_, err = r.Write(newResultFileFixture(t))
		require.ErrorContains(t, err, "destination changed")
		r.Close()
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, "replacement", string(data))
		data, err = os.ReadFile(moved)
		require.NoError(t, err)
		if overwrite {
			require.Equal(t, "previous", string(data))
		} else {
			require.Empty(t, data)
		}
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Len(t, entries, 2)
	}
}
