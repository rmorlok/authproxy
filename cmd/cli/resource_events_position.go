package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
)

// resourceEventPositionVersion is the format of resourceEventPosition.
const resourceEventPositionVersion = 1

// resourceEventPosition is the content of a position file: where a consumer of
// the resource event stream resumes.
type resourceEventPosition struct {
	Version int `json:"version"`

	// Continue is the opaque metadata.continue of the last page consumed.
	Continue string `json:"continue"`

	// Filters are the endpoint's filter parameters that Continue was created
	// with. The token already applies them. They are kept here as well to detect
	// a run that asks for other ones, which the token would silently ignore.
	Filters url.Values `json:"filters"`
}

// loadResourceEventPosition reads the continue token saved at path. It returns
// an empty token when the file doesn't exist, and an error when it was saved
// with filters other than the given ones, whatever the order of their values.
func loadResourceEventPosition(path string, filters url.Values) (string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("cannot read position file: %w", err)
	}

	var position resourceEventPosition
	if err := json.Unmarshal(data, &position); err != nil ||
		position.Version != resourceEventPositionVersion ||
		position.Continue == "" {
		return "", fmt.Errorf("%s is not a resource event position file", path)
	}

	sameValues := func(a, b []string) bool {
		return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
	}
	if !maps.EqualFunc(position.Filters, filters, sameValues) {
		return "", fmt.Errorf(
			"position file %s was saved with different filters (%q); use the same filters or another file",
			path, position.Filters.Encode(),
		)
	}

	return position.Continue, nil
}

// saveResourceEventPosition replaces the position at path. The file is written
// beside it and renamed, so an interrupted save leaves the earlier position,
// from which events repeat but none are skipped.
func saveResourceEventPosition(path, continueToken string, filters url.Values) (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("cannot save position: %w", err)
		}
	}()

	data, err := json.Marshal(resourceEventPosition{
		Version:  resourceEventPositionVersion,
		Continue: continueToken,
		Filters:  filters,
	})
	if err != nil {
		return err
	}

	// CreateTemp makes the file readable by its owner only.
	file, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	// After a successful rename there is nothing left to remove.
	defer os.Remove(file.Name())

	_, err = file.Write(append(data, '\n'))
	if err == nil {
		// Without the sync, a power loss could keep the rename but not the data.
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}

	return os.Rename(file.Name(), path)
}
