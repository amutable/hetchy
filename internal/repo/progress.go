package repo

import "context"

// Progress hears how long work is going, to tell the client: stage names
// what is being done, as Git words it ("Resolving deltas"), and done counts
// how much of total (0 when unknown). A stage ends with a call where done
// equals total. It is called often, from one goroutine at a time; it
// decides how often to tell anyone.
type Progress func(stage string, done, total int64)

// progressEvery is how many units of work pass between calls to Progress,
// besides each stage's last.
const progressEvery = 4096

type progressKey struct{}

// WithProgress returns ctx carrying p, which work done under ctx (a push's
// indexing) reports to.
func WithProgress(ctx context.Context, p Progress) context.Context {
	return context.WithValue(ctx, progressKey{}, p)
}

// progressFrom returns the Progress ctx carries, or one that tells no one.
func progressFrom(ctx context.Context) Progress {
	if p, ok := ctx.Value(progressKey{}).(Progress); ok && p != nil {
		return p
	}
	return func(string, int64, int64) {}
}

// ticker counts units of one stage, reporting every progressEvery of them
// and at the end. With per above 1, it reports units of per ticks (a
// stage that goes over each object several times reports objects).
type ticker struct {
	p           Progress
	stage       string
	done, total int64
	per         int64
}

func (t *ticker) tick() {
	t.done++
	if t.done%progressEvery == 0 && t.done < t.total {
		t.p(t.stage, t.done/t.unit(), t.total/t.unit())
	}
}

func (t *ticker) unit() int64 { return max(t.per, 1) }

// end reports the stage finished, unless it had nothing to do (as Git
// says nothing of resolving deltas for a pack without any).
func (t *ticker) end() {
	if t.total > 0 {
		t.p(t.stage, t.total/t.unit(), t.total/t.unit())
	}
}
