package cli

import (
	"errors"
	"fmt"

	"github.com/Anastylosis/shared/previews"
)

// A tool that changes the library acts on a preview: the preview is kept
// under an id, and the tool takes that id and nothing that could widen it.

const mcpMostPart = 50 // entries of a preview in one answer

type keptPreview struct {
	// page is one part of the preview, from an offset.
	page func(id string, offset int) any
	// ids are the entries that can be acted on, in order.
	ids  []string
	plan any
}

// previewError is why a preview cannot be used, as the AI is told.
func previewError(err error) error {
	var other *previews.OtherKindError
	switch {
	case errors.Is(err, previews.ErrNoID):
		return mcpInvalid("preview_id is empty; it comes from the preview")
	case errors.As(err, &other):
		return mcpInvalid("%s", other)
	case errors.Is(err, previews.ErrGone):
		return &mcpError{Code: "preview_gone", Message: "there is no such preview: one works once, for an hour, until a newer one of its kind replaces it, and not after custodian was restarted; make a new one and show it to the user again"}
	case errors.Is(err, previews.ErrExpired):
		return &mcpError{Code: "preview_gone", Message: "the preview got older than an hour before it was this job's turn, so nothing was done; make a new one"}
	}
	return err
}

// mcpPart cuts what fits in one answer out of a long list, and says where the
// rest starts.
func mcpPart[E any](all []E, offset int) (part []E, next int) {
	room := mcpAnswer
	return previews.Part(all, offset, mcpMostPart, &room)
}

// pickOnly is the choice among a preview's entries, in its order.
func pickOnly(only, known []string) ([]string, error) {
	chosen, err := previews.Pick(only, known)
	var wrong *previews.PickError
	switch {
	case errors.As(err, &wrong) && errors.Is(err, previews.ErrPickedTwice):
		return nil, mcpInvalid("only: %q is named twice", clipText(fmt.Sprint(wrong.Entry), mcpText))
	case errors.As(err, &wrong):
		return nil, mcpInvalid("only: the preview has no entry %q that can be acted on; take the ids from it exactly", clipText(fmt.Sprint(wrong.Entry), mcpText))
	case err != nil && only != nil:
		return nil, mcpInvalid("only is empty: name entries of the preview, or leave it out for all of them")
	case err != nil:
		return nil, mcpInvalid("this preview has nothing to apply")
	}
	return chosen, nil
}
