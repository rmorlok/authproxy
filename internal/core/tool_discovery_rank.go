package core

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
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
)

// toolSearchPosition is a private ordering key. It is meaningful only within
// one search over the same query and candidate data.
type toolSearchPosition struct {
	score int
	id    apid.ID
}

// rankedToolDescriptor pairs an accepted descriptor with its ordering key.
type rankedToolDescriptor struct {
	descriptor *api.ToolDescriptor
	position   toolSearchPosition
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
) ([]rankedToolDescriptor, error) {
	if limit < 1 || limit > api.MaxToolSearchLimit+1 {
		return nil, fmt.Errorf("%w: tool candidate rank limit must be between 1 and %d", ErrInvalidArgument, api.MaxToolSearchLimit+1)
	}
	if err := query.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidArgument, err)
	}

	terms, err := toolSearchTerms(query.Query)
	if err != nil {
		return nil, err
	}

	if len(terms) == 0 && strings.TrimSpace(query.Query) != "" {
		// A punctuation-only query has no matches. Still validate the selector
		// so malformed filters fail the same way as they would during the scan.
		if _, err := database.ParseLabelSelector(query.LabelSelector); err != nil {
			return nil, err
		}
		return []rankedToolDescriptor{}, ctx.Err()
	}

	best := make([]rankedToolDescriptor, 0, limit)
	err = s.walkAuthorizedToolCandidates(ctx, ra, query.LabelSelector, apid.ID(query.ToolSetID), func(candidate database.ToolCandidate) (pagination.KeepGoing, error) {
		score, matches := scoreToolCandidate(candidate, terms)
		if !matches {
			return pagination.Continue, nil
		}

		position := toolSearchPosition{score: score, id: candidate.Id}

		if after != nil && compareToolSearchPositions(position, *after) <= 0 {
			return pagination.Continue, nil
		}

		if len(best) == limit && compareToolSearchPositions(position, best[limit-1].position) >= 0 {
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

		index, _ := slices.BinarySearchFunc(best, position, func(item rankedToolDescriptor, position toolSearchPosition) int {
			return compareToolSearchPositions(item.position, position)
		})

		best = slices.Insert(best, index, rankedToolDescriptor{descriptor: descriptor, position: position})

		return pagination.Continue, nil
	})
	if err != nil {
		return nil, err
	}

	return best, nil
}

// compareToolSearchPositions puts higher scores first and breaks ties by Tool
// ID in Go string order, independent of the database's collation.
func compareToolSearchPositions(a, b toolSearchPosition) int {
	if a.score != b.score {
		return cmp.Compare(b.score, a.score)
	}
	return cmp.Compare(a.id, b.id)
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
	scoreToolSearchField(terms, termScores, string(candidate.Name), 7)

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
