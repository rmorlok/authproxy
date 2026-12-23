package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/rmorlok/authproxy/internal/schema/api"
)

// resultFileManifest identifies the complete JSON result written to disk. It
// summarizes the result without including the arguments or result payload.
type resultFileManifest struct {
	Path         string                `json:"path"`
	Bytes        int64                 `json:"bytes"`
	ToolID       string                `json:"toolId"`
	Revision     uint64                `json:"revision"`
	InvocationID string                `json:"invocationId"`
	IsError      bool                  `json:"isError"`
	ContentTypes []api.ToolContentType `json:"contentTypes"`
}

// resultFile reserves a private output file for one invocation. A new
// destination is reserved directly. Overwriting an existing file stages the
// new result separately so failures preserve the previous result.
type resultFile struct {
	path string
	file *os.File

	// writePath is the owned reservation or staging file. Clearing it after a
	// successful write leaves the published result in place during cleanup.
	writePath string
	writeInfo os.FileInfo

	// previous is the identity of the existing destination for an overwrite.
	// A nil value means the destination is the reservation itself.
	previous os.FileInfo
}

// reserveResultFile opens a mode-0600 file before the caller starts an
// invocation. Overwrite requires an existing regular file and a writable
// directory for staging. Errors omit local paths and payloads.
func reserveResultFile(path string, overwrite bool) (*resultFile, error) {
	if path == "" {
		return nil, errors.New("result file path is required")
	}

	r := &resultFile{path: path, writePath: path}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		if !overwrite {
			return nil, errors.New("result file already exists (use --overwrite)")
		}
		// Check without following symbolic links. Overwriting a directory,
		// link, or special file is never a supported result destination.
		r.previous, err = os.Lstat(path)
		if err != nil || !r.previous.Mode().IsRegular() {
			return nil, errors.New("result file destination must be a regular file")
		}
		// Preserve the directory prefix exactly. Cleaning a path containing
		// symlinked directories and .. could select a different directory.
		directory, _ := filepath.Split(path)
		if directory == "" {
			directory = "."
		}
		file, err = os.CreateTemp(directory, ".authproxy-result-*")
		if err == nil {
			r.writePath = file.Name()
		}
	}
	if err != nil {
		return nil, errors.New("cannot reserve result file")
	}
	r.file = file
	r.writeInfo, err = file.Stat()
	// Apply the full owner-only permission mode, even under a restrictive
	// umask. Both creation paths already forbid group and other access.
	if err != nil || file.Chmod(0600) != nil {
		r.Close()
		return nil, errors.New("cannot reserve private result file")
	}
	return r, nil
}

// sameResultFile reports whether a path still refers to the expected regular
// file. It does not follow symlinks, and an absent or replaced path fails the
// check even if its new contents happen to be identical.
func sameResultFile(path string, expected os.FileInfo) bool {
	if expected == nil {
		return false
	}
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular() && os.SameFile(info, expected)
}

// Write uses the reservation exactly once to publish the validated Tool result
// as compact JSON. An overwrite is installed by renaming the completed staging
// file over the previously observed destination. On any local failure the
// caller receives an error and no manifest.
func (r *resultFile) Write(result *api.ToolResult) (resultFileManifest, error) {
	if r.file == nil {
		return resultFileManifest{}, errors.New("result file reservation is closed")
	}
	defer r.Close()

	// Marshal the typed result directly to preserve exact numbers and explicit
	// null in structured content. This also rejects invalid raw JSON up front.
	if result == nil {
		return resultFileManifest{}, errors.New("cannot encode result file")
	}
	data, err := json.Marshal(result)
	if err != nil {
		return resultFileManifest{}, errors.New("cannot encode result file")
	}
	data = append(data, '\n')

	if !sameResultFile(r.writePath, r.writeInfo) || (r.previous != nil && !sameResultFile(r.path, r.previous)) {
		return resultFileManifest{}, errors.New("result file destination changed")
	}
	// Retain private permissions if the reservation's mode changed while
	// the invocation ran. Check the complete write and close before publishing.
	if err := r.file.Chmod(0600); err != nil {
		return resultFileManifest{}, errors.New("cannot write private result file")
	}
	n, err := r.file.Write(data)
	if err != nil || n != len(data) {
		return resultFileManifest{}, errors.New("cannot write result file")
	}
	err = r.file.Close()
	r.file = nil
	if err != nil {
		return resultFileManifest{}, errors.New("cannot close result file")
	}
	if !sameResultFile(r.writePath, r.writeInfo) {
		return resultFileManifest{}, errors.New("result file destination changed")
	}
	if r.previous != nil {
		// Avoid replacing a file that changed identity while the request was
		// in flight. Rename keeps the entire old result until publication.
		if !sameResultFile(r.path, r.previous) {
			return resultFileManifest{}, errors.New("result file destination changed")
		}
		if err := os.Rename(r.writePath, r.path); err != nil {
			return resultFileManifest{}, errors.New("cannot install result file")
		}
	}
	if !sameResultFile(r.path, r.writeInfo) {
		return resultFileManifest{}, errors.New("result file destination changed")
	}
	r.writePath = ""

	contentTypes := make([]api.ToolContentType, 0)
	for _, block := range result.Content {
		if !slices.Contains(contentTypes, block.Type) {
			contentTypes = append(contentTypes, block.Type)
		}
	}
	return resultFileManifest{
		Path: r.path, Bytes: int64(n), ToolID: result.ToolID, Revision: result.Revision,
		InvocationID: result.InvocationID, IsError: result.IsError, ContentTypes: contentTypes,
	}, nil
}

// Close releases the reservation and removes an unused file that still has the
// identity created by reserveResultFile. It can be called repeatedly, including
// after Write. Completed results and files belonging to other writers remain.
func (r *resultFile) Close() {
	if r.file != nil {
		_ = r.file.Close()
		r.file = nil
	}
	if r.writePath != "" && sameResultFile(r.writePath, r.writeInfo) {
		_ = os.Remove(r.writePath)
	}
	r.writePath = ""
}
