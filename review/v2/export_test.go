package v2

import "context"

func ReviewCandidates(ctx context.Context, input Request, provider Provider, options Options) (*Report, error) {
	// Candidate fixtures exercise one agent unless the test explicitly requests both.
	if options.Profile == "" {
		options.Profile = ProfileFCR
	}
	return review(ctx, input, provider, options, false)
}
