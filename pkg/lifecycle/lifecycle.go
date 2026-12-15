// Copyright (c) 2018 IoTeX
// This source code is provided ‘as is’ and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

// Package lifecycle provides application models' lifecycle management.
package lifecycle

import (
	"context"
	"errors"

	"golang.org/x/sync/errgroup"
)

// Model is application model which may require to start and stop in application lifecycle.
type Model interface{}

// Starter is Model has a Start method.
type Starter interface {
	// Start runs on lifecycle start phase.
	Start(context.Context) error
}

// Stopper is Model has a Stop method.
type Stopper interface {
	// Stop runs on lifecycle stop phase.
	Stop(context.Context) error
}

// StartStopper is the interface that groups Start and Stop.
type StartStopper interface {
	Starter
	Stopper
}

// Lifecycle manages lifecycle for models. Currently a Lifecycle has two phases: Start and Stop.
// All models are expected to succeed on both phases.
type Lifecycle struct {
	models []Model
}

// Add adds a model into LifeCycle.
func (lc *Lifecycle) Add(m Model) { lc.models = append(lc.models, m) }

// AddModels adds multiple models into LifeCycle.
func (lc *Lifecycle) AddModels(m ...Model) { lc.models = append(lc.models, m...) }

// OnStart runs models OnStart function if models implemented it. All OnStart functions will be run in parallel.
// Models receive the caller's context for use throughout their lifetime.
func (lc *Lifecycle) OnStart(ctx context.Context) error {
	var g errgroup.Group
	for _, m := range lc.models {
		if starter, ok := m.(Starter); ok {
			g.Go(func() error { return starter.Start(ctx) })
		}
	}
	return g.Wait()
}

// OnStop runs models' Stop functions in parallel and collects their errors.
func (lc *Lifecycle) OnStop(ctx context.Context) error {
	var g errgroup.Group
	errs := make([]error, len(lc.models))
	for i, m := range lc.models {
		if stopper, ok := m.(Stopper); ok {
			g.Go(func() error { errs[i] = stopper.Stop(ctx); return nil })
		}
	}
	_ = g.Wait()
	return errors.Join(errs...)
}

// OnStartSequentially runs models' Start function if models implemented it.
func (lc *Lifecycle) OnStartSequentially(ctx context.Context) error {
	for _, m := range lc.models {
		if starter, ok := m.(Starter); ok {
			if err := starter.Start(ctx); err != nil {
				return err
			}
		}
	}
	return nil
}

// OnStopSequentially runs models' Stop functions in reverse order and collects their errors.
func (lc *Lifecycle) OnStopSequentially(ctx context.Context) error {
	var errs []error
	for i := len(lc.models) - 1; i >= 0; i-- {
		if stopper, ok := lc.models[i].(Stopper); ok {
			if err := stopper.Stop(ctx); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}
