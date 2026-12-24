package schema

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"sync"

	"github.com/rmorlok/authproxy/internal/thirdparty/jsonschema"
)

//go:embed **/schema*.json api/*/schema*.json resources/*/schema*.json
var schemaFs embed.FS

type schemaIdStruct struct {
	Id string `json:"$id"`
}

var schemaOnce sync.Once
var schemaCompiler *jsonschema.Compiler
var schemaErr error
var schemaCache = make(map[string]*jsonschema.Schema)
var compileMutex sync.RWMutex

func loadSchemasOnce() error {
	schemaOnce.Do(func() {
		schemaCompiler = jsonschema.NewCompiler()

		err := fs.WalkDir(schemaFs, ".", func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}

			if d.IsDir() {
				return nil
			}

			schemaBytes, err := schemaFs.ReadFile(path)
			if err != nil {
				return fmt.Errorf("failed to read schema file '%s': %w", path, err)
			}

			var schemaId schemaIdStruct
			if err := json.Unmarshal(schemaBytes, &schemaId); err != nil {
				return fmt.Errorf("failed to parse json for '%s': %w", path, err)
			}

			return schemaCompiler.AddResource(schemaId.Id, bytes.NewReader(schemaBytes))
		})

		if err != nil {
			schemaErr = fmt.Errorf("failed to walk schema embed to load config schemas: %w", err)
		}
	})

	return schemaErr
}

// CompileSchema loads the named embedded schema and resolves its references.
// Concurrent callers share cached schemas, and the shared compiler serializes
// compilation on cache misses.
func CompileSchema(schemaId string) (*jsonschema.Schema, error) {
	if err := loadSchemasOnce(); err != nil {
		return nil, err
	}

	var s *jsonschema.Schema
	var ok bool
	compileMutex.RLock()
	s, ok = schemaCache[schemaId]
	compileMutex.RUnlock()

	if ok {
		return s, nil
	}

	// A cache miss must also hold the lock while using the shared compiler:
	// compilation mutates its resource and schema state, including references.
	compileMutex.Lock()
	defer compileMutex.Unlock()
	if s, ok := schemaCache[schemaId]; ok {
		return s, nil
	}

	compiled, err := schemaCompiler.Compile(schemaId)
	if err != nil {
		return nil, fmt.Errorf("failed to compile schema '%s': %w", schemaId, err)
	}

	schemaCache[schemaId] = compiled

	return schemaCache[schemaId], nil
}
