package acp

import (
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"testing"
)

// Generated from kernel/src/boundaries.ts with node --import tsx.
type boundariesGoldenFixture struct {
	ParseCases []struct {
		Ref    string          `json:"ref"`
		Parsed *ParsedBoundary `json:"parsed"`
	} `json:"parseCases"`
	Cases []struct {
		Name     string                `json:"name"`
		StartRef string                `json:"startRef"`
		EndRef   string                `json:"endRef"`
		Messages []CoreMessage         `json:"messages"`
		State    CompressionState      `json:"state"`
		Result   *boundaryGoldenResult `json:"result"`
		Error    *boundaryGoldenError  `json:"error"`
	} `json:"cases"`
}

type boundaryGoldenResult struct {
	StartIndex        int          `json:"startIndex"`
	EndIndex          int          `json:"endIndex"`
	MessageIDs        []string     `json:"messageIds"`
	NestedBlockIDs    []string     `json:"nestedBlockIds"`
	BoundaryKind      BoundaryKind `json:"boundaryKind"`
	ProtectedGaps     []int        `json:"protectedGaps"`
	SnappedBoundaries []string     `json:"snappedBoundaries"`
	ReversedNote      *string      `json:"reversedNote"`
}

type boundaryGoldenError struct {
	Name     string `json:"name"`
	Code     string `json:"code"`
	Kind     string `json:"kind"`
	Endpoint string `json:"endpoint"`
	Message  string `json:"message"`
}

func TestBoundariesGoldenFixtureFromTypeScript(t *testing.T) {
	data, err := os.ReadFile("testdata/boundaries.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture boundariesGoldenFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.ParseCases) == 0 || len(fixture.Cases) == 0 {
		t.Fatal("fixture is empty")
	}
	for _, test := range fixture.ParseCases {
		parsed := ParseBoundary(test.Ref)
		if test.Parsed == nil {
			if parsed != nil {
				t.Fatalf("ParseBoundary(%q) = %+v, want nil", test.Ref, parsed)
			}
			continue
		}
		if parsed == nil || *parsed != *test.Parsed {
			t.Fatalf("ParseBoundary(%q) = %+v, want %+v", test.Ref, parsed, test.Parsed)
		}
	}

	for _, test := range fixture.Cases {
		state := test.State
		resolved, err := ResolveBoundaries(ResolveBoundariesInput{
			StartRef: test.StartRef,
			EndRef:   test.EndRef,
			Messages: test.Messages,
			State:    &state,
		})
		if test.Error != nil {
			if err == nil {
				t.Fatalf("%s: expected error %+v, got result %+v", test.Name, test.Error, resolved)
			}
			if test.Error.Code == "BOUNDARY_NOT_FOUND" {
				var notFound *BoundaryNotFoundError
				if !errors.As(err, &notFound) {
					t.Fatalf("%s: error type = %T (%v)", test.Name, err, err)
				}
				if notFound.Code != test.Error.Code || notFound.Kind != test.Error.Kind ||
					notFound.Endpoint != test.Error.Endpoint || notFound.Message != test.Error.Message {
					t.Fatalf("%s: error = %+v, want %+v", test.Name, notFound, test.Error)
				}
			} else if err.Error() != test.Error.Message {
				t.Fatalf("%s: error = %q, want %q", test.Name, err.Error(), test.Error.Message)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", test.Name, err)
		}
		if test.Result == nil {
			t.Fatalf("%s: fixture has neither result nor error", test.Name)
		}
		want := test.Result
		if resolved.StartIndex != want.StartIndex || resolved.EndIndex != want.EndIndex ||
			resolved.BoundaryKind != want.BoundaryKind ||
			!reflect.DeepEqual(resolved.MessageIDs, want.MessageIDs) ||
			!reflect.DeepEqual(resolved.NestedBlockIDs, want.NestedBlockIDs) ||
			!reflect.DeepEqual(resolved.ProtectedGaps, want.ProtectedGaps) ||
			!reflect.DeepEqual(resolved.SnappedBoundaries, want.SnappedBoundaries) ||
			!stringPtrEqual(resolved.ReversedNote, want.ReversedNote) {
			t.Fatalf("%s: resolved = %+v, want %+v", test.Name, resolved, want)
		}
	}
}
