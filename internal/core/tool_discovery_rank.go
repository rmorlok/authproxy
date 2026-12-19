package core

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	authcore "github.com/rmorlok/authproxy/internal/apauth/core"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/schema/api"
	"github.com/rmorlok/authproxy/internal/schema/resources/meta"
	"github.com/rmorlok/authproxy/internal/util/pagination"
)

const (
	// Bound ranking work per candidate regardless of the request and source text sizes.
	maxToolSearchQueryBytes       = 512
	maxToolSearchTerms            = 16
	maxToolSearchDescriptionBytes = 4096
	maxToolSearchTermScore        = 8
)

// toolSearchPosition is a private ordering key. It is meaningful only within
// one search over the same query and candidate data.
type toolSearchPosition struct {
	score     int
	id        apid.ID
	timestamp time.Time
}

// rankedToolDescriptor pairs an accepted descriptor with its ordering key.
type rankedToolDescriptor struct {
	descriptor *api.ToolDescriptor
	position   toolSearchPosition
}

// rankedToolBatch contains a bounded descriptor window and a fingerprint of
// the whole authorized matching candidate stream, including earlier pages.
type rankedToolBatch struct {
	items              []rankedToolDescriptor
	catalogFingerprint string
}

// toolSearchCatalogEntry captures identity, revision, source, searchable
// metadata, and connection readiness context. The revision identifies the
// authored definition, while score captures the current ranking projection.
// Probe health remains a live observation independent of selection.
type toolSearchCatalogEntry struct {
	ID                  apid.ID
	Revision            uint64
	Name                string
	Namespace           string
	ToolSetID           apid.ID
	SourceGeneration    *uint64
	ConnectionID        apid.ID
	ConnectionName      string
	ConnectionState     database.ConnectionState
	ConnectorID         apid.ID
	ConnectorGeneration uint64
	Labels              database.Labels
	Keywords            string
	Verbs               []string
	Score               int
	SortTimestamp       time.Time // SortTimestamp is populated only when the chosen order uses a Tool timestamp.
}

// rankToolCandidates keeps up to limit accepted descriptors that follow after
// in rank order. project reauthorizes and filters a competitive candidate,
// returning nil to skip it. A discarded candidate never fills or evicts a
// slot. The complete scan lets a later database batch outrank an earlier one.
// limit may include one lookahead slot.
func (s *service) rankToolCandidates(
	ctx context.Context,
	ra *authcore.RequestAuth,
	query api.ToolSearchQuery,
	limit int,
	after *toolSearchPosition,
	project func(database.ToolCandidate) (*api.ToolDescriptor, error),
) (rankedToolBatch, error) {
	if limit < 1 || limit > api.MaxToolSearchLimit+1 {
		return rankedToolBatch{}, fmt.Errorf("%w: tool candidate rank limit must be between 1 and %d", ErrInvalidArgument, api.MaxToolSearchLimit+1)
	}
	if err := query.Validate(); err != nil {
		return rankedToolBatch{}, fmt.Errorf("%w: %s", ErrInvalidArgument, err)
	}

	orderField, order, err := query.ResolveOrderBy()
	if err != nil {
		return rankedToolBatch{}, fmt.Errorf("%w: %s", ErrInvalidArgument, err)
	}

	compare := func(a, b toolSearchPosition) int {
		return compareToolSearchPositions(a, b, orderField, order)
	}

	terms, err := toolSearchTerms(query.Query)
	if err != nil {
		return rankedToolBatch{}, err
	}

	if len(terms) == 0 && strings.TrimSpace(query.Query) != "" {
		// A punctuation-only query has no matches. Still validate the selector
		// so malformed filters fail the same way as they would during the scan.
		if _, err := database.ParseLabelSelector(query.LabelSelector); err != nil {
			return rankedToolBatch{}, err
		}
		return rankedToolBatch{
			items:              []rankedToolDescriptor{},
			catalogFingerprint: sha256Hex(nil),
		}, ctx.Err()
	}

	best := make([]rankedToolDescriptor, 0, limit)
	catalog := sha256.New()
	catalogEncoder := json.NewEncoder(catalog)
	err = s.walkAuthorizedToolCandidates(
		ctx,
		ra,
		query.LabelSelector,
		apid.ID(query.ToolSetID),
		func(candidate database.ToolCandidate) (pagination.KeepGoing, error) {
			score, matches := scoreToolCandidate(candidate, terms)
			if !matches {
				return pagination.Continue, nil
			}

			position := toolSearchPosition{
				score: score,
				id:    candidate.Id,
			}
			switch orderField {
			case api.ToolSearchOrderByCreatedAt:
				position.timestamp = candidate.CreatedAt.UTC()
			case api.ToolSearchOrderByUpdatedAt:
				position.timestamp = candidate.UpdatedAt.UTC()
			}

			// Hash matching candidates before applying the continuation or window.
			// The scan has already checked exact permissions, so denied Tools cannot
			// invalidate an authorized caller's cursor. JSON encodes labels in sorted
			// key order and separates each record with a newline.
			if err := catalogEncoder.Encode(toolSearchCatalogEntry{
				ID:                  candidate.Id,
				Revision:            candidate.ActiveRevision,
				Name:                string(candidate.Name),
				Namespace:           candidate.Namespace,
				ToolSetID:           candidate.ToolSetId,
				SourceGeneration:    candidate.SourceGeneration,
				ConnectionID:        candidate.ConnectionId,
				ConnectionName:      string(candidate.ConnectionName),
				ConnectionState:     candidate.ConnectionState,
				ConnectorID:         candidate.ConnectorId,
				ConnectorGeneration: candidate.ConnectorGeneration,
				Labels:              candidate.Labels,
				Keywords:            candidate.Keywords,
				Verbs:               candidate.Verbs,
				Score:               score,
				SortTimestamp:       position.timestamp,
			}); err != nil {
				return pagination.Stop, err
			}

			if after != nil && compare(position, *after) <= 0 {
				return pagination.Continue, nil
			}

			if len(best) == limit && compare(position, best[limit-1].position) >= 0 {
				return pagination.Continue, nil
			}

			// Only candidates that could enter the page need a captured descriptor.
			// Keep the current worst result until the replacement passes projection.
			descriptor, err := project(candidate)
			if err != nil {
				return pagination.Stop, err
			}

			if descriptor == nil {
				return pagination.Continue, nil
			}
			if len(best) == limit {
				best = best[:limit-1]
			}

			index, _ := slices.BinarySearchFunc(
				best,
				position,
				func(item rankedToolDescriptor, position toolSearchPosition) int {
					return compare(item.position, position)
				},
			)

			best = slices.Insert(best, index, rankedToolDescriptor{
				descriptor: descriptor,
				position:   position},
			)

			return pagination.Continue, nil
		},
	)
	if err != nil {
		return rankedToolBatch{}, err
	}

	return rankedToolBatch{
		items:              best,
		catalogFingerprint: hex.EncodeToString(catalog.Sum(nil)),
	}, nil
}

// compareToolSearchPositions applies the requested field and direction. Time
// sort ties follow the same ID direction as resource lists. Relevance ties
// retain ascending Tool IDs. Comparisons use Go string and instant order so
// database collations and time zones cannot change the result.
func compareToolSearchPositions(
	a, b toolSearchPosition,
	field api.ToolSearchOrderByField,
	order pagination.OrderBy,
) int {
	var compared int
	
	switch field {
	case api.ToolSearchOrderByRelevance:
		compared = cmp.Compare(a.score, b.score)
	case api.ToolSearchOrderByCreatedAt, api.ToolSearchOrderByUpdatedAt:
		compared = a.timestamp.Compare(b.timestamp)
	case api.ToolSearchOrderByID:
		compared = cmp.Compare(a.id, b.id)
	}
	if compared == 0 {
		compared = cmp.Compare(a.id, b.id)
		if field == api.ToolSearchOrderByRelevance {
			return compared
		}
	}

	if order.IsDesc() {
		return -compared
	}

	return compared
}

// toolSearchTerms returns distinct lowercased words in query order. Invalid or
// oversized queries fail before any candidate rows are read.
func toolSearchTerms(query string) ([]string, error) {
	if len(query) > maxToolSearchQueryBytes || !utf8.ValidString(query) {
		return nil, fmt.Errorf("%w: tool search query must be valid UTF-8 with at most %d bytes", ErrInvalidArgument, maxToolSearchQueryBytes)
	}
	var terms []string
	for term := range strings.FieldsFuncSeq(strings.ToLower(query), isToolSearchSeparator) {
		if slices.Contains(terms, term) {
			continue
		}
		if len(terms) == maxToolSearchTerms {
			return nil, fmt.Errorf("%w: tool search query must have at most %d distinct words", ErrInvalidArgument, maxToolSearchTerms)
		}
		terms = append(terms, term)
	}
	return terms, nil
}

// isToolSearchSeparator splits names and prose into words. Combining marks
// remain with neighboring letters in scripts that use them.
func isToolSearchSeparator(r rune) bool {
	return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsMark(r)
}

// scoreToolCandidate requires every term to match somewhere in the candidate.
// Each term scores once at its strongest match. A blank query lists candidates
// without relevance scoring.
func scoreToolCandidate(candidate database.ToolCandidate, terms []string) (int, bool) {
	if len(terms) == 0 {
		return 0, true
	}

	var scores [maxToolSearchTerms]int
	termScores := scores[:len(terms)]

	// A complete word adds one point, so each field's prefix still outranks
	// a complete word in a lower-priority field.
	scoreToolSearchField(terms, termScores, string(candidate.Name), maxToolSearchTermScore-1)

	description := candidate.Description
	if len(description) > maxToolSearchDescriptionBytes {
		// Drop a potentially partial word and UTF-8 sequence at the byte limit.
		description = strings.TrimRightFunc(
			description[:maxToolSearchDescriptionBytes],
			func(r rune) bool {
				return r == utf8.RuneError || !isToolSearchSeparator(r)
			},
		)
	}

	scoreToolSearchField(terms, termScores, description, 5)
	scoreToolSearchField(terms, termScores, candidate.Keywords, 3)
	for key, value := range candidate.Labels {
		if strings.HasPrefix(key, meta.SystemLabelPrefix) {
			continue
		}
		scoreToolSearchField(terms, termScores, key, 1)
		scoreToolSearchField(terms, termScores, value, 1)
	}

	total := 0
	for _, score := range termScores {
		if score == 0 {
			return 0, false
		}
		total += score
	}
	return total, true
}

// scoreToolSearchField records the strongest prefix or whole-word match for
// each term. Repeated words and label iteration order cannot change the result.
func scoreToolSearchField(terms []string, scores []int, text string, prefixScore int) {
	for word := range strings.FieldsFuncSeq(strings.ToLower(text), isToolSearchSeparator) {
		for i, term := range terms {
			switch {
			case word == term:
				scores[i] = max(scores[i], prefixScore+1)
			case strings.HasPrefix(word, term):
				scores[i] = max(scores[i], prefixScore)
			}
		}
	}
}
