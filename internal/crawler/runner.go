package crawler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
)

type Runner struct {
	Store     *Store
	Discovery *Discovery
	Measurer  Measurer
	Config    Config
	Log       *slog.Logger
}

func (r *Runner) Collect(ctx context.Context) error {
	if r.Log == nil {
		r.Log = slog.Default()
	}
	phases := []struct {
		name    string
		pending func(context.Context, int) ([]string, error)
		work    func(context.Context, string) error
	}{
		{"DNS records", r.Store.PendingDomains, func(ctx context.Context, item string) error {
			result, err := r.Discovery.Discover(ctx, item)
			if err != nil {
				return err
			}
			return r.Store.SaveDomain(ctx, result)
		}},
		{"host addresses", r.Store.PendingHosts, func(ctx context.Context, item string) error {
			result, err := r.Discovery.Addresses(ctx, item)
			if err != nil {
				return err
			}
			return r.Store.SaveAddresses(ctx, result)
		}},
		{"IP measurements", r.Store.PendingIPs, func(ctx context.Context, item string) error {
			result, err := r.Measurer.Measure(ctx, item)
			if err != nil {
				return err
			}
			return r.Store.SaveMeasurement(ctx, result)
		}},
	}
	for _, phase := range phases {
		if phase.name == "host addresses" {
			if err := r.Store.QueueHosts(ctx); err != nil {
				return err
			}
		}
		if phase.name == "IP measurements" {
			if err := r.Store.QueueIPs(ctx); err != nil {
				return err
			}
		}
		count := 0
		for {
			items, err := phase.pending(ctx, r.Config.BatchSize)
			if err != nil {
				return err
			}
			if len(items) == 0 {
				break
			}
			if err = parallel(ctx, items, r.Config.Workers, phase.work); err != nil {
				return fmt.Errorf("%s: %w", phase.name, err)
			}
			count += len(items)
			r.Log.Info("batch completed", "phase", phase.name, "processed", count)
		}
	}
	return r.Store.Ready(ctx)
}

func parallel(parent context.Context, items []string, workers int, work func(context.Context, string) error) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	jobs := make(chan string)
	var wg sync.WaitGroup
	var once sync.Once
	var first error
	for i := 0; i < min(workers, len(items)); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case item, ok := <-jobs:
					if !ok {
						return
					}
					if err := work(ctx, item); err != nil {
						once.Do(func() { first = fmt.Errorf("%s: %w", item, err); cancel() })
						return
					}
				}
			}
		}()
	}
dispatch:
	for _, item := range items {
		select {
		case <-ctx.Done():
			break dispatch
		case jobs <- item:
		}
	}
	close(jobs)
	wg.Wait()
	return errors.Join(first, parent.Err())
}
