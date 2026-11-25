package evaluate

import (
	"context"

	"github.com/sagart-cactus/sprintfoundry/internal/checks"
	"github.com/sagart-cactus/sprintfoundry/internal/container"
)

// Baseline runs the suite against the unchanged application. Set
// req.Candidate to the image of the base, not of a change. It returns the
// graded report only: it makes no evidence and signs nothing, because a
// result on the base is not a verdict on any change.
func Baseline(ctx context.Context, cli container.CLI, req Request) (checks.Report, error) {
	res, err := Run(ctx, cli, req)
	if err != nil {
		return checks.Report{}, err
	}
	return res.Report, nil
}
