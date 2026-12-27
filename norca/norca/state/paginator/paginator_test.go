// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package paginator

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"github.com/stretchr/testify/require"
)

func TestPaginator(t *testing.T) {
	ci.Parallel(t)
	ids := []string{"0", "1", "2", "3", "4", "5", "6", "7", "8", "9"}

	cases := []struct {
		name              string
		perPage           int32
		nextToken         string
		expected          []string
		expectedNextToken string
		expectedError     string
	}{
		{
			name:              "size-3 page-1",
			perPage:           3,
			expected:          []string{"0", "1", "2"},
			expectedNextToken: "3",
		},
		{
			name:              "size-5 page-2 stop before end",
			perPage:           5,
			nextToken:         "3",
			expected:          []string{"3", "4", "5", "6", "7"},
			expectedNextToken: "8",
		},
		{
			name:              "page-2 reading off the end",
			perPage:           10,
			nextToken:         "5",
			expected:          []string{"5", "6", "7", "8", "9"},
			expectedNextToken: "",
		},
		{
			name:              "starting off the end",
			perPage:           5,
			nextToken:         "a",
			expected:          []string{},
			expectedNextToken: "",
		},
		{
			name:          "error during append",
			expectedError: "failed to append",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {

			iter := newTestIterator(ids)
			tokenizer := testTokenizer{}
			opts := structs.QueryOptions{
				PerPage:   tc.perPage,
				NextToken: tc.nextToken,
			}

			results := []string{}
			paginator, err := NewPaginator(iter, tokenizer, nil, opts,
				func(raw interface{}) error {
					if tc.expectedError != "" {
						return errors.New(tc.expectedError)
					}

					result := raw.(*mockObject)
					results = append(results, result.id)
					return nil
				},
			)
			require.NoError(t, err)

			nextToken, err := paginator.Page()
			if tc.expectedError == "" {
				require.NoError(t, err)
				require.Equal(t, tc.expected, results)
				require.Equal(t, tc.expectedNextToken, nextToken)
			} else {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.expectedError)
			}
		})
	}

}

// helpers for pagination tests

// implements Iterator interface
type testResultIterator struct {
	results chan interface{}
}

func (i testResultIterator) Next() interface{} {
	select {
	case raw := <-i.results:
		if raw == nil {
			return nil
		}

		m := raw.(*mockObject)
		return m
	default:
		return nil
	}
}

type mockObject struct {
	id        string
	namespace string
}

func (m *mockObject) GetNamespace() string {
	return m.namespace
}

func newTestIterator(ids []string) testResultIterator {
	iter := testResultIterator{results: make(chan interface{}, 20)}
	for _, id := range ids {
		iter.results <- &mockObject{id: id}
	}
	return iter
}

func newTestIteratorWithMocks(mocks []*mockObject) testResultIterator {
	iter := testResultIterator{results: make(chan interface{}, 20)}
	for _, m := range mocks {
		iter.results <- m
	}
	return iter
}

// implements Tokenizer interface
type testTokenizer struct{}

func (t testTokenizer) GetToken(raw interface{}) string {
	return raw.(*mockObject).id
}

type indexedObject struct {
	id          string
	createIndex uint64
}

func (o *indexedObject) GetID() string          { return o.id }
func (o *indexedObject) GetCreateIndex() uint64 { return o.createIndex }

type sliceIterator struct{ items []interface{} }

func (s *sliceIterator) Next() interface{} {
	if len(s.items) == 0 {
		return nil
	}
	next := s.items[0]
	s.items = s.items[1:]
	return next
}

// TestPaginator_CreateIndexTokens asserts that paging through elements
// ordered by create index returns each element once, also where the create
// index gains a digit.
func TestPaginator_CreateIndexTokens(t *testing.T) {
	ci.Parallel(t)

	var all []interface{}
	for i := uint64(7); i <= 12; i++ {
		all = append(all, &indexedObject{id: fmt.Sprintf("id-%d", i), createIndex: i})
	}
	tokenizer := NewStructsTokenizer(nil, StructsTokenizerOptions{WithCreateIndex: true, WithID: true})

	var seen []string
	token := ""
	for page := 0; page < 10; page++ {
		iter := &sliceIterator{items: slices.Clone(all)}
		p, err := NewPaginator(iter, tokenizer, nil,
			structs.QueryOptions{PerPage: 2, NextToken: token},
			func(raw interface{}) error {
				seen = append(seen, raw.(*indexedObject).id)
				return nil
			})
		must.NoError(t, err)
		token, err = p.Page()
		must.NoError(t, err)
		if token == "" {
			break
		}
	}
	must.Eq(t, []string{"id-7", "id-8", "id-9", "id-10", "id-11", "id-12"}, seen)
}

// The name of one namespace can be another one with "-" and more behind it, which
// sorts before the separator of the token. Whoever follows the tokens gets each job
// once, and the pages end.
func TestPaginator_NamespaceTokens(t *testing.T) {
	ci.Parallel(t)

	store := state.TestStateStore(t)
	require.NoError(t, store.UpsertNamespaces(5, []*structs.Namespace{{Name: "dev"}, {Name: "dev-eu"}}))
	want := []string{"dev/a", "dev/a.b", "dev/b", "dev-eu/a", "dev-eu/b"}
	for i, id := range want {
		job := mock.Job()
		job.Namespace, job.ID, _ = strings.Cut(id, "/")
		require.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, uint64(10+i), nil, job))
	}

	var got []string
	opts := structs.QueryOptions{PerPage: 1}
	for range want {
		iter, err := store.Jobs(nil)
		require.NoError(t, err)
		pages, err := NewPaginator(iter, NewStructsTokenizer(iter, StructsTokenizerOptions{WithNamespace: true, WithID: true}), nil, opts,
			func(raw any) error {
				job := raw.(*structs.Job)
				got = append(got, job.Namespace+"/"+job.ID)
				return nil
			})
		require.NoError(t, err)
		opts.NextToken, err = pages.Page()
		require.NoError(t, err)
	}
	require.Equal(t, want, got)
	require.Empty(t, opts.NextToken)
}

func TestNewPaginator_FilterPattern(t *testing.T) {
	ci.Parallel(t)

	create := func(pattern string) error {
		_, err := NewPaginator(newTestIterator(nil), testTokenizer{}, nil,
			structs.QueryOptions{Filter: fmt.Sprintf("ID matches %q", pattern)}, nil)
		return err
	}
	must.NoError(t, create(strings.Repeat("a", 10_000)))
	err := create(strings.Repeat("a", 10_001))
	must.ErrorContains(t, err, "10001")
	must.ErrorContains(t, err, "10000")
}
