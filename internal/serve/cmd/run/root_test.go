package run

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRunCmdMaxCostRejectsNonFiniteAndKeepsTinyPositive(t *testing.T) {
	// Breaking edit: drop math.IsNaN and math.IsInf from the --max-cost guard.
	for _, value := range []string{"NaN", "+Inf", "-Inf"} {
		t.Run(value, func(t *testing.T) {
			fx := newSlotFixture(t, nil)
			_, err := fx.runSlotOnce(t, []string{"--max-cost", value}, nil, "must not run")
			require.Error(t, err)
			normalizedErr := strings.Join(strings.Fields(err.Error()), " ")
			require.Contains(t, normalizedErr, "--max-cost: invalid value")
			require.Zero(t, fx.requests(), "invalid cost must be rejected before a provider call")
		})
	}

	t.Run("tiny positive", func(t *testing.T) {
		fx := newSlotFixture(t, nil)
		_, err := fx.runSlotOnce(t, []string{"--max-cost", "1e-300"}, nil, "reach provider")
		require.Error(t, err)
		normalizedErr := strings.Join(strings.Fields(err.Error()), " ")
		require.NotContains(t, normalizedErr, "--max-cost: invalid value")
		require.Positive(t, fx.requests(), "a representable positive cost must be accepted by the real CLI")
	})
}

func withStdin(t *testing.T, f *os.File) {
	t.Helper()
	prev := os.Stdin
	os.Stdin = f
	t.Cleanup(func() { os.Stdin = prev })
}

func TestMaybePrependStdinRegularFile(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "stdin-*.txt")
	require.NoError(t, err)
	_, err = f.WriteString("piped content")
	require.NoError(t, err)
	_, err = f.Seek(0, io.SeekStart)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })
	withStdin(t, f)

	got, err := MaybePrependStdin("the prompt")
	require.NoError(t, err)
	require.Equal(t, "piped content\n\nthe prompt", got)
}

func TestMaybePrependStdinPipeCleanInput(t *testing.T) {
	r, w, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })
	withStdin(t, r)
	_, err = w.WriteString("piped content")
	require.NoError(t, err)
	require.NoError(t, w.Close())

	got, err := MaybePrependStdin("the prompt")
	require.NoError(t, err)
	require.Equal(t, "piped content\n\nthe prompt", got)
}

func TestReadStdinPipeIdleWithoutBytes(t *testing.T) {
	for _, prompt := range []string{"the prompt", ""} {
		t.Run(prompt, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, w := io.Pipe()
				defer r.Close()
				defer w.Close()
				const grace = time.Second
				done := make(chan error, 1)
				go func() {
					_, err := readStdinPipe(context.Background(), r, prompt, grace)
					done <- err
				}()
				synctest.Wait()
				timer := time.NewTimer(grace)
				defer timer.Stop()
				select {
				case err := <-done:
					require.Error(t, err)
				case <-timer.C:
					synctest.Wait()
					select {
					case err := <-done:
						require.Error(t, err)
					default:
						t.Fatal("idle pipe did not return after grace")
					}
				}
			})
		})
	}
}

func TestReadStdinPipeFirstByteGapThenEOF(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, w := io.Pipe()
		defer r.Close()
		const grace = time.Second
		done := make(chan struct {
			text string
			err  error
		}, 1)
		go func() {
			text, err := readStdinPipe(context.Background(), r, "prompt", grace)
			done <- struct {
				text string
				err  error
			}{text, err}
		}()
		_, err := w.Write([]byte("first"))
		require.NoError(t, err)
		synctest.Wait()
		// Advance beyond the idle grace, then deliver more bytes. A first-byte
		// timeout must not discard data once the stream has started.
		timer := time.NewTimer(grace + time.Nanosecond)
		<-timer.C
		synctest.Wait()
		_, err = w.Write([]byte(" rest"))
		require.NoError(t, err)
		require.NoError(t, w.Close())
		res := <-done
		require.NoError(t, res.err)
		require.Equal(t, "first rest\n\nprompt", res.text)
	})
}

func TestReadStdinPipeCancellationAfterFirstByte(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, w := io.Pipe()
		defer r.Close()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := readStdinPipe(ctx, r, "prompt", time.Hour)
			done <- err
		}()
		_, err := w.Write([]byte("first"))
		require.NoError(t, err)
		synctest.Wait()
		cancel()
		synctest.Wait()
		require.ErrorIs(t, <-done, context.Canceled)
	})
}

func TestReadStdinPipePartialReadError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, w := io.Pipe()
		defer r.Close()
		wantErr := errors.New("broken pipe")
		done := make(chan struct {
			text string
			err  error
		}, 1)
		go func() {
			text, err := readStdinPipe(context.Background(), r, "prompt", time.Hour)
			done <- struct {
				text string
				err  error
			}{text, err}
		}()
		_, err := w.Write([]byte("partial"))
		require.NoError(t, err)
		synctest.Wait()
		_ = w.CloseWithError(wantErr)
		synctest.Wait()
		res := <-done
		require.ErrorIs(t, res.err, wantErr)
		require.Equal(t, "prompt", res.text)
	})
}

func TestReadStdinPipeCleanEmptyEOF(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, w := io.Pipe()
		defer r.Close()
		done := make(chan struct {
			text string
			err  error
		}, 1)
		go func() {
			text, err := readStdinPipe(context.Background(), r, "prompt", time.Second)
			done <- struct {
				text string
				err  error
			}{text, err}
		}()
		synctest.Wait()
		require.NoError(t, w.Close())
		synctest.Wait()
		res := <-done
		require.NoError(t, res.err)
		require.Equal(t, "prompt", res.text)
	})
}

func TestReadRunPromptIdlePipe(t *testing.T) {
	for _, tc := range []struct {
		name  string
		args  string
		files string
		want  string
	}{
		{name: "args", args: "argument prompt", want: "argument prompt"},
		{name: "files", files: "file prompt", want: "file prompt"},
		{name: "both", args: "argument prompt", files: "file prompt", want: "file prompt\n\nargument prompt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, w := io.Pipe()
				defer r.Close()
				defer w.Close()
				var stderr strings.Builder
				got, warning, err := readRunPrompt(context.Background(), tc.args, tc.files, &stderr,
					func(ctx context.Context, prompt string, grace time.Duration) (string, error) {
						return readStdinPipe(ctx, r, prompt, grace)
					})
				require.NoError(t, err)
				require.Equal(t, tc.want, got)
				for _, phrase := range []string{"stdin pipe", "no data", "ignored"} {
					require.Contains(t, warning, phrase)
					require.Contains(t, stderr.String(), phrase)
				}
			})
		})
	}

	t.Run("no prompt", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r, w := io.Pipe()
			defer r.Close()
			defer w.Close()
			var stderr strings.Builder
			_, _, err := readRunPrompt(context.Background(), "", "", &stderr,
				func(ctx context.Context, prompt string, grace time.Duration) (string, error) {
					return readStdinPipe(ctx, r, prompt, grace)
				})
			require.Error(t, err)
			require.Contains(t, err.Error(), "idle stdin pipe")
		})
	})
}

func TestInstallRunDeadline(t *testing.T) {
	t.Setenv("RUSH_RUN_DEFAULT_HARD_TIMEOUT", "5s")
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		want    time.Duration
	}{
		{name: "explicit", timeout: time.Second, want: time.Second},
		{name: "default", timeout: 0, want: 5 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := installRunDeadline(context.Background(), tc.timeout, func(int) {})
				defer cancel()
				r, w := io.Pipe()
				defer r.Close()
				defer w.Close()
				readDone := make(chan error, 1)
				go func() {
					_, _, err := readRunPrompt(ctx, "prompt", "", io.Discard,
						func(ctx context.Context, prompt string, grace time.Duration) (string, error) {
							deadline, ok := ctx.Deadline()
							if !ok {
								return prompt, errors.New("missing deadline")
							}
							want := time.Now().Add(tc.want)
							if deadline.Sub(want) > time.Millisecond || want.Sub(deadline) > time.Millisecond {
								return prompt, errors.New("unexpected deadline")
							}
							return readStdinPipe(ctx, r, prompt, grace)
						})
					readDone <- err
				}()
				writeDone := make(chan error, 1)
				go func() {
					_, err := w.Write([]byte("x"))
					writeDone <- err
				}()
				synctest.Wait()
				select {
				case err := <-writeDone:
					require.NoError(t, err)
				case <-time.After(tc.want + time.Second):
					t.Fatal("timed out writing to stdin pipe")
				}
				synctest.Wait()
				select {
				case err := <-readDone:
					require.ErrorIs(t, err, context.DeadlineExceeded)
				case <-time.After(tc.want + time.Second):
					t.Fatal("timed out waiting for prompt read")
				}
				cancel()
			})
		})
	}
}

func TestSlotHolderCommandExactLabels(t *testing.T) {
	t.Parallel()
	require.Equal(t, "rush run", slotHolderCommand("", ""))
	require.Equal(t, "rush run session=s1", slotHolderCommand("s1", ""))
	require.Equal(t, "rush run worktree=lane", slotHolderCommand("s1", "lane"))
}
