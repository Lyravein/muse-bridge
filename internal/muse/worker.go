package muse

import (
	"context"
	"sync"
	"time"
)

// opFunc runs one operation against a live tunnel. It is invoked by the FIFO
// worker, never concurrently with another operation.
type opFunc func(ctx context.Context, tun Tunnel) error

// tunnelJob is one queued operation.
type tunnelJob struct {
	ctx  context.Context
	fn   opFunc
	done chan struct{}
	err  error
}

// worker serializes every upstream operation on one goroutine so the single
// Noise cipher state and the single VM are never used concurrently.
type worker struct {
	d      *DirectClient
	mu     sync.Mutex
	queue  []*tunnelJob
	active bool
	kick   chan struct{}
	quit   chan struct{}
	wg     sync.WaitGroup
	once   sync.Once
}

func newWorker(d *DirectClient) *worker {
	return &worker{d: d, kick: make(chan struct{}, 1), quit: make(chan struct{})}
}

// submit enqueues fn and blocks until it finishes or ctx is done. The job is
// never dropped silently: on cancellation before it starts it is removed from
// the queue and the caller sees ctx.Err().
func (w *worker) submit(ctx context.Context, fn opFunc) error {
	w.ensureRunning()
	job := &tunnelJob{ctx: ctx, fn: fn, done: make(chan struct{})}
	w.mu.Lock()
	w.queue = append(w.queue, job)
	w.mu.Unlock()
	w.signal()

	select {
	case <-job.done:
		return job.err
	case <-ctx.Done():
		w.mu.Lock()
		for i, q := range w.queue {
			if q == job {
				w.queue = append(w.queue[:i], w.queue[i+1:]...)
				w.mu.Unlock()
				job.err = ctx.Err()
				close(job.done)
				return job.err
			}
		}
		w.mu.Unlock()
		<-job.done
		return job.err
	}
}

// depth reports queued plus active operations, for /admin status.
func (w *worker) depth() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := len(w.queue)
	if w.active {
		n++
	}
	return n
}

func (w *worker) signal() {
	select {
	case w.kick <- struct{}{}:
	default:
	}
}

// loop drains the queue one job at a time.
func (w *worker) loop() {
	defer w.wg.Done()
	for {
		w.mu.Lock()
		if len(w.queue) == 0 {
			w.active = false
			w.mu.Unlock()
			select {
			case <-w.kick:
				continue
			case <-w.quit:
				return
			}
		}
		job := w.queue[0]
		w.queue = w.queue[1:]
		if job.ctx.Err() != nil {
			job.err = job.ctx.Err()
			close(job.done)
			w.mu.Unlock()
			continue
		}
		w.active = true
		w.mu.Unlock()

		job.err = w.execute(job)
		close(job.done)
	}
}

// execute resolves a tunnel and runs the job. A dial failure before the job's
// own pre-send boundary is safe to retry once because no prompt was written.
func (w *worker) execute(job *tunnelJob) error {
	tun, err := w.d.currentTunnel(job.ctx)
	if err != nil {
		w.d.setLastError(err.Error())
		return err
	}
	err = job.fn(job.ctx, tun)
	if err != nil && isTransportFailure(err) && !isPossiblyDispatched(err) {
		w.d.dropTunnel()
		if tun2, dialErr := w.d.currentTunnel(job.ctx); dialErr == nil {
			err = job.fn(job.ctx, tun2)
		}
	}
	if err != nil {
		w.d.setLastError(err.Error())
	}
	return err
}

func (w *worker) ensureRunning() {
	w.once.Do(func() {
		w.wg.Add(1)
		go w.loop()
	})
}

// startKeepalive runs the periodic /api/session refresh and VM wake loop.
func (w *worker) startKeepalive(interval time.Duration) {
	if interval <= 0 {
		interval = time.Hour
	}
	w.ensureRunning()
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-w.quit:
				return
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				_, _ = w.d.RenewAndWake(ctx)
				cancel()
			}
		}
	}()
}

// stop halts the loop and the keepalive goroutine after the queue drains.
func (w *worker) stop() {
	w.mu.Lock()
	select {
	case <-w.quit:
		w.mu.Unlock()
		return
	default:
	}
	close(w.quit)
	for _, job := range w.queue {
		job.err = context.Canceled
		close(job.done)
	}
	w.queue = nil
	w.mu.Unlock()
	w.signal()
	w.wg.Wait()
}
