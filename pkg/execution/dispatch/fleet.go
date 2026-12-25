package dispatch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/absmach/propeller/pkg/execution"
)

// Artifacts opens the approved task bytes. Honor the bounded context throughout
// the read. A worker never receives a download credential or arbitrary URL.
type Artifacts func(ctx context.Context, tenant, taskID, digest string) (io.ReadCloser, error)

type Fleet struct {
	workers   []Worker
	open      Artifacts
	rejected  atomic.Uint64
	mu        sync.Mutex
	readiness map[[2]string]health
}

var _ execution.Readiness = (*Fleet)(nil)

func NewFleet(workers []Worker, open Artifacts) (*Fleet, error) {
	if len(workers) == 0 || open == nil {
		return nil, execution.ErrInvalid
	}
	id := regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	names := map[[2]string]bool{}
	pins := map[[sha256.Size]byte]bool{}
	for i := range workers {
		w := &workers[i]
		name := [2]string{w.Tenant, w.ID}
		if !id.MatchString(w.Tenant) || !id.MatchString(w.ID) || !id.MatchString(w.Pool) ||
			names[name] || pins[w.PeerSHA256] || w.PeerSHA256 == [sha256.Size]byte{} ||
			w.Address == "" || w.ServerName == "" || w.Roots == nil ||
			len(w.Certificate.Certificate) == 0 || w.Certificate.PrivateKey == nil {
			return nil, execution.ErrInvalid
		}
		names[name], pins[w.PeerSHA256] = true, true
	}

	return &Fleet{workers: slices.Clone(workers), open: open}, nil
}

type health struct {
	seen  time.Time
	ready bool
}

// ReadyWorkers counts workers whose latest authenticated readiness
// observation succeeded in the last minute. It reports whether there were
// any recent observations. Placement always probes independently.
func (d *Dispatcher) ReadyWorkers(tenant string) (count int64, observed bool) {
	f := d.fleet
	f.mu.Lock()
	defer f.mu.Unlock()
	since := time.Now().Add(-time.Minute)
	for id, h := range f.readiness {
		if id[0] == tenant && h.seen.After(since) {
			observed = true
			if h.ready {
				count++
			}
		}
	}

	return count, observed
}

// RejectedReplies counts stale, malformed, incompatible or fenced responses.
// It has no per-tenant labels and retains no private invocation data.
func (f *Fleet) RejectedReplies() uint64 { return f.rejected.Load() }

// Check probes live state on every activation, resume and placement. There is
// no positive Manager cache that can survive loss of code on the Proplet.
func (f *Fleet) Check(ctx context.Context, tenant, taskID string, fn execution.FunctionVersion) (execution.Confirmation, error) {
	_, observed, err := f.place(ctx, deployment{Tenant: tenant, TaskID: taskID, Function: fn}, "", nil)

	return observed, err
}

// Release drops one exact cache binding on a trusted worker after the caller
// has authorized retirement. It does not cancel calls or revoke a revision.
// Missing code is already released, so a lost acknowledgement is safe to retry.
func (f *Fleet) Release(ctx context.Context, tenant, workerID, taskID string, fn execution.FunctionVersion) error {
	ctx, stop := context.WithTimeout(ctx, checkTimeout)
	defer stop()
	for i := range f.workers {
		w := &f.workers[i]
		if w.Tenant != tenant || w.ID != workerID || w.Pool != fn.Pool {
			continue
		}
		dep := deployment{Tenant: tenant, TaskID: taskID, Function: fn}
		resp, _, err := f.exchange(ctx, *w, w.request(release, dep, nil), nil)
		if err != nil {
			return err
		}
		switch resp.Status {
		case "released", missingCode:
			return nil
		case workerBusy:
			return execution.ErrNotReady
		case deploymentMismatch:
			return execution.ErrMismatch
		case "denied":
			return execution.ErrUnapproved
		default:
			return ErrIncompatible
		}
	}

	return ErrIncompatible
}

func (f *Fleet) exchange(ctx context.Context, w Worker, req request, body []byte) (reply, []byte, error) {
	resp, result, err := w.exchange(ctx, req, body)
	if errors.Is(err, ErrStale) || errors.Is(err, ErrIncompatible) {
		f.rejected.Add(1)
	}

	return resp, result, err
}

func (f *Fleet) place(ctx context.Context, d deployment, previous string, allowed func(Worker) error) (Worker, execution.Confirmation, error) {
	ctx, stop := context.WithTimeout(ctx, loadTimeout+checkTimeout)
	defer stop()
	// Ineligible routes can occur anywhere in the pool. Rotate from the
	// durable assignment, then recheck permissions and readiness on every hop.
	start := 0
	var candidates []int
	for i := range f.workers {
		w := &f.workers[i]
		if w.Tenant == d.Tenant && w.Pool == d.Function.Pool {
			candidates = append(candidates, i)
			if w.ID == previous {
				start = len(candidates)
			}
		}
	}
	if len(candidates) == 0 {
		return Worker{}, execution.Confirmation{}, ErrIncompatible
	}
	outcome := execution.ErrUnapproved
	for i := range candidates {
		w := f.workers[candidates[(start+i)%len(candidates)]]
		if allowed != nil {
			if err := allowed(w); err != nil {
				if errors.Is(err, execution.ErrNotReady) {
					outcome = execution.ErrNotReady
				}

				continue
			}
		}
		observed, err := f.prepare(ctx, w, d)
		if ctx.Err() == nil {
			f.mu.Lock()
			if f.readiness == nil {
				f.readiness = make(map[[2]string]health)
			}
			f.readiness[[2]string{w.Tenant, w.ID}] = health{seen: time.Now(), ready: err == nil}
			f.mu.Unlock()
		}
		if err == nil {
			return w, observed, nil
		}
		// One offline but potentially compatible worker is enough to make
		// the placement retryable, regardless of the order of other probes.
		if !errors.Is(outcome, execution.ErrNotReady) {
			outcome = err
		}
		if ctx.Err() != nil {
			break
		}
	}

	return Worker{}, execution.Confirmation{}, outcome
}

func (f *Fleet) prepare(ctx context.Context, w Worker, d deployment) (execution.Confirmation, error) {
	probe, stop := context.WithTimeout(ctx, checkTimeout)
	resp, _, err := f.exchange(probe, w, w.request(check, d, nil), nil)
	stop()
	if err != nil {
		return execution.Confirmation{}, err
	}
	if resp.Status == missingCode {
		// Only the authenticated worker reporting the miss is reloaded.
		data, err := f.artifact(ctx, d)
		if err != nil {
			return execution.Confirmation{}, err
		}
		resp, _, err = f.exchange(ctx, w, w.request(load, d, nil), data)
		if err != nil {
			return execution.Confirmation{}, err
		}
	}
	switch resp.Status {
	case "ready":
		observed := resp.Request.Deployment
		fn := observed.Function

		return execution.Confirmation{
			Ready: true, TaskID: observed.TaskID, Digest: fn.Digest, Export: fn.Export,
			InterfaceVersion: fn.InterfaceVersion, Pool: fn.Pool,
		}, nil
	case workerBusy, "deadline", missingCode:
		return execution.Confirmation{}, execution.ErrNotReady
	case "digest_mismatch", "signature_mismatch", deploymentMismatch, "invalid_component":
		return execution.Confirmation{}, execution.ErrMismatch
	default:
		return execution.Confirmation{}, ErrIncompatible
	}
}

func (f *Fleet) artifact(ctx context.Context, d deployment) ([]byte, error) {
	src, err := f.open(ctx, d.Tenant, d.TaskID, d.Function.Digest)
	if err != nil || src == nil {
		return nil, execution.ErrNotReady
	}
	defer src.Close()
	data, err := io.ReadAll(io.LimitReader(src, maxBody+1))
	if err != nil {
		return nil, execution.ErrNotReady
	}
	sum := sha256.Sum256(data)
	if len(data) == 0 || len(data) > maxBody || "sha256:"+hex.EncodeToString(sum[:]) != d.Function.Digest {
		return nil, execution.ErrMismatch
	}

	return data, nil
}
