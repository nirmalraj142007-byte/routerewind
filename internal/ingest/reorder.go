package ingest

import (
	"container/heap"
	"context"
	"sync"
)

// reorder is the reorder buffer between the decode pool and the reducer
// (blueprint §6, R18): decoded files arrive in any order and leave strictly
// in file-index order.
//
// Admission is bounded by a window of tokens: a file index may enter the
// pipeline only while it is less than next + window, where next is the index
// the consumer waits for. The lister takes a token before it releases an
// index; the consumer returns it after the file has been consumed. So every
// file between the lister and the reducer (opening, queued, decoding, or
// decoded and waiting here) lies in [next, next+window), and the heap never
// holds more than window decoded files. When one file is slow, the window
// fills behind it and intake stops (the decoders wait for work) until it
// arrives: memory stays bounded and, because the slow file is always inside
// the window, the pipeline cannot deadlock on it.
type reorder struct {
	window int
	tokens chan struct{} // one per file admitted and not yet consumed

	mu      sync.Mutex
	h       batchHeap
	next    int
	maxOcc  int
	arrived chan struct{} // capacity 1: a push happened since the consumer last looked
}

func newReorder(window int) *reorder {
	return &reorder{
		window:  window,
		tokens:  make(chan struct{}, window),
		arrived: make(chan struct{}, 1),
	}
}

// admit blocks until file index i may enter the pipeline (i < next+window),
// or ctx is done.
func (r *reorder) admit(ctx context.Context) error {
	select {
	case r.tokens <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// push adds a decoded file. It never blocks: admission already bounded it.
func (r *reorder) push(b *Batch) {
	r.mu.Lock()
	heap.Push(&r.h, b)
	r.maxOcc = max(r.maxOcc, r.h.Len())
	r.mu.Unlock()
	select {
	case r.arrived <- struct{}{}:
	default:
	}
}

// pop returns the next file in order, waiting for it to arrive, or nil and
// ctx's error once ctx is done, even if the file is already here.
func (r *reorder) pop(ctx context.Context) (*Batch, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		r.mu.Lock()
		if r.h.Len() > 0 && r.h[0].Index == r.next {
			b, _ := heap.Pop(&r.h).(*Batch)
			r.mu.Unlock()
			return b, nil
		}
		r.mu.Unlock()
		select {
		case <-r.arrived:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// done marks the file popped last as consumed and lets one more file in.
func (r *reorder) done() {
	r.mu.Lock()
	r.next++
	r.mu.Unlock()
	<-r.tokens
}

// MaxOccupancy is the most decoded files the buffer held at once.
func (r *reorder) MaxOccupancy() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.maxOcc
}

// batchHeap is a min-heap of decoded files keyed by file index.
type batchHeap []*Batch

func (h batchHeap) Len() int           { return len(h) }
func (h batchHeap) Less(i, j int) bool { return h[i].Index < h[j].Index }
func (h batchHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *batchHeap) Push(x any) {
	b, _ := x.(*Batch)
	*h = append(*h, b)
}

func (h *batchHeap) Pop() any {
	old := *h
	b := old[len(old)-1]
	old[len(old)-1] = nil
	*h = old[:len(old)-1]
	return b
}
