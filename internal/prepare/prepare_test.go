package prepare_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/getbarn/barn/internal/prepare"
)

func TestParallelRunsStepsConcurrentlyAndReportsFailingSubStep(t *testing.T) {
	t.Parallel()
	p, err := prepare.Open(filepath.Join(t.TempDir(), "setup.json"), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	// Two steps that each signal entry and wait for the other: they can only
	// finish if Parallel runs them concurrently.
	started := make(chan struct{}, 2)
	both := make(chan struct{})
	go func() {
		<-started
		<-started
		close(both)
	}()

	p.Begin("/wt-concurrent", func(context.Context) ([]prepare.Step, error) {
		step := func(name string) prepare.Step {
			return prepare.Step{Name: name, Run: func(ctx context.Context, _ io.Writer) error {
				started <- struct{}{}
				select {
				case <-both:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(5 * time.Second):
					return errors.New("steps did not run concurrently")
				}
			}}
		}
		return []prepare.Step{prepare.Parallel(step("database"), step("bucket a"))}, nil
	}, false)

	st, err := p.Wait(context.Background(), "/wt-concurrent")
	if err != nil || st.State != prepare.Ready {
		t.Fatalf("concurrent wait = %+v, %v; want Ready", st, err)
	}

	// Failure lets already-started sibling steps settle (avoiding aborting a
	// container DB clone mid-flight) while preserving a nested Sequence's exact
	// failing sub-step name and output.
	siblingSettled := false
	p.Begin("/wt-fail", func(context.Context) ([]prepare.Step, error) {
		return []prepare.Step{prepare.Parallel(
			prepare.Step{Name: "database", Run: func(_ context.Context, _ io.Writer) error {
				time.Sleep(30 * time.Millisecond)
				siblingSettled = true
				return nil
			}},
			prepare.Sequence(
				prepare.Step{Name: "bucket ok", Run: func(_ context.Context, out io.Writer) error {
					io.WriteString(out, "ok\n")
					return nil
				}},
				prepare.Step{Name: "bucket broken", Run: func(_ context.Context, out io.Writer) error {
					io.WriteString(out, "s3 access denied\n")
					return errors.New("boom")
				}},
			),
		)}, nil
	}, false)

	st, err = p.Wait(context.Background(), "/wt-fail")
	if err != nil || st.State != prepare.Failed {
		t.Fatalf("fail wait = %+v, %v; want Failed", st, err)
	}
	if !siblingSettled {
		t.Fatal("sibling step did not settle before Parallel returned")
	}
	if st.Step != "bucket broken" || st.Error != "boom" || len(st.Output) != 1 || st.Output[0] != "s3 access denied" {
		t.Fatalf("failed status = %+v, want step='bucket broken' error='boom' output=['s3 access denied']", st)
	}
}
