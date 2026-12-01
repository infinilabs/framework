// Copyright (C) INFINI Labs & INFINI LIMITED.
//
// The INFINI Framework is offered under the GNU Affero General Public License v3.0
// and as commercial software.
//
// For commercial licensing, contact us at:
//   - Website: infinilabs.com
//   - Email: hello@infini.ltd
//
// Open Source licensed under AGPL V3:
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program. If not, see <http://www.gnu.org/licenses/>.

/*
Copyright Medcl (m AT medcl.net)

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

   http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package pipeline

import (
	"runtime"
	"strings"
	"time"

	log "github.com/cihub/seelog"
	"infini.sh/framework/core/config"
	"infini.sh/framework/core/errors"
	"infini.sh/framework/core/event"
	"infini.sh/framework/core/global"
	"infini.sh/framework/core/stats"
)

type ProcessorBase interface {
	Name() string
}

type Processor interface {
	ProcessorBase
	Process(s *Context) error
}

// BatchProcessor is an OPTIONAL extension of Processor for processors
// that operate more efficiently on a whole batch of records at once
// (sampling, rate limiting, aggregation, batched enrichment lookups).
//
// A batch-splitting host (for_each) type-asserts each sub-processor:
//   - implementing ProcessBatch -> called once per batch with all decoded
//     records (drop by removing from the slice; mutate in place)
//   - not implementing it      -> called per record via Process, exactly
//     as before — single-record semantics are fully preserved
//
// Implementing ProcessBatch does NOT relieve a processor of Process:
// hosts that are not batch-aware still call the per-record path.
type BatchProcessor interface {
	Processor
	ProcessBatch(ctx *Context, records []*event.Event) error
}

type Releaser interface {
	Release() error
}

// Processors is an implementation of the Processor interface that holds an
// ordered list of child Processors and runs them in sequence when its Process
// method is called.
type Processors struct {
	SkipCatchError bool // skip catch internal error
	List           []Processor
}

type Closer interface {
	Close() error
}

func Close(p Processor) error {
	if closer, ok := p.(Closer); ok {
		return closer.Close()
	}
	return nil
}

func NewPipelineList() *Processors {
	return &Processors{}
}

// NewPipeline compiles a chain at the default batch scope with contract
// validation for unconstrained processors only (legacy-compatible).
func NewPipeline(cfg []*config.Config) (*Processors, error) {
	return newPipelineWithScope(cfg, ScopeInfo{Kind: ScopeBatch}, false)
}

// NewPipelineWithScope compiles a chain under an explicit scope: record
// hosts (for_each/lane_consumer) pass their codec/lane namespace so
// processor contracts are placement-checked at compile time. `direct`
// marks the host's own processor array (gates batch_only granularity).
func NewPipelineWithScope(cfg []*config.Config, scope ScopeInfo, direct bool) (*Processors, error) {
	return newPipelineWithScope(cfg, scope, direct)
}

func newPipelineWithScope(cfg []*config.Config, scope ScopeInfo, direct bool) (*Processors, error) {

	if cfg == nil || len(cfg) == 0 {
		return nil, errors.Errorf("invalid processor config")
	}

	procs := NewPipelineList()

	for stepIdx, procConfig := range cfg {
		// Handle if/then/else processor which has multiple top-level keys.
		if procConfig.HasField("if") {
			p, err := NewIfElseThenProcessorWithScope(procConfig, scope)
			if err != nil {
				return nil, errors.Wrap(err, "failed to make if/then/else processor")
			}
			// an if/else entry itself is not a BatchProcessor member; its
			// contract (if any) still validates against this scope
			if err := validatePlacement(p, stepIdx, scope, false); err != nil {
				if scope.Strict {
					return nil, err
				}
				log.Warnf("contract (non-strict): %v", err)
			}
			procs.AddProcessor(p)
			continue
		}

		// Handle the case/branches multi-way dispatch: like if/then/else it
		// owns its step and its arm chains must compile under the enclosing
		// scope for contract placement.
		if procConfig.HasField("case") {
			p, err := NewCaseProcessorWithScope(procConfig, scope)
			if err != nil {
				return nil, errors.Wrap(err, "failed to make case/branches processor")
			}
			if err := validatePlacement(p, stepIdx, scope, false); err != nil {
				if scope.Strict {
					return nil, err
				}
				log.Warnf("contract (non-strict): %v", err)
			}
			procs.AddProcessor(p)
			continue
		}

		if len(procConfig.GetFields()) != 1 {
			return nil, errors.Errorf("each processor must have exactly one "+
				"action, but found %d actions (%v)",
				len(procConfig.GetFields()),
				strings.Join(procConfig.GetFields(), ","))
		}

		actionName := procConfig.GetFields()[0]
		actionCfg, err := procConfig.Child(actionName, -1)
		if err != nil {
			return nil, err
		}

		//fmt.Println("get plugin:",actionName,actionCfg)

		gen, exists := registry.processorReg[actionName]
		if !exists {
			var validActions []string
			for k := range registry.processorReg {
				validActions = append(validActions, k)

			}
			return nil, errors.Errorf("the processor %s does not exist. valid processors: %v", actionName, strings.Join(validActions, ", "))
		}

		constructor := gen.ProcessorPlugin()
		plugin, err := constructor(actionCfg)
		if err != nil {
			return nil, err
		}

		p, ok := plugin.(Processor)
		if ok {
			cacheProcessorContract(p)
			if err := validatePlacement(p, stepIdx, scope, direct); err != nil {
				if scope.Strict {
					return nil, err
				}
				log.Warnf("contract (non-strict): %v", err)
			}
			// hosts with nested chains (for_each, lane_consumer) compile
			// them warn-only at construction; hand them the enclosing
			// scope so a strict compile reaches the sub-chain as well
			if sa, isScopeAware := p.(ScopeAwareProcessor); isScopeAware {
				if err := sa.ApplyScope(scope); err != nil {
					if scope.Strict {
						return nil, err
					}
					log.Warnf("contract (non-strict): %v", err)
				}
			}
			procs.AddProcessor(p)
		} else {
			return nil, errors.Errorf("invalid processor: [%v]", plugin.Name())
		}
	}

	if len(procs.List) > 0 {
		log.Debugf("generated new processors: %s", procs.String())
	}
	return procs, nil
}

func (procs *Processors) AddProcessor(p Processor) {
	p1, ok := p.(Processor)
	if !ok {
		panic("invalid processor")
	}
	procs.List = append(procs.List, p1)
}

func (procs *Processors) AddProcessors(p Processors) {
	// Subtlety: it is important here that we append the individual elements of
	// p, rather than p itself, even though
	// p implements the processors.Processor interface. This is
	// because the contents of what we return are later pulled out into a
	// processing.group rather than a processors.Processors, and the two have
	// different error semantics: processors.Processors aborts processing on
	// any error, whereas processing.group only aborts on fatal errors. The
	// latter is the most common behavior, and the one we are preserving here for
	// backwards compatibility.
	// We are unhappy about this and have plans to fix this inconsistency at a
	// higher level, but for now we need to respect the existing semantics.
	procs.List = append(procs.List, p.List...)
}

func (procs *Processors) All() []Processor {
	if procs == nil || len(procs.List) == 0 {
		return nil
	}

	ret := make([]Processor, len(procs.List))
	for i, p := range procs.List {
		ret[i] = p
	}
	return ret
}

func (procs *Processors) Close() error {
	var errs errors.Errors
	for _, p := range procs.List {
		err := Close(p)
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errs.Err()
}

func (procs *Processors) Release() {
	for _, p := range procs.List {
		if releaser, ok := p.(Releaser); ok {
			err := releaser.Release()
			if err != nil {
				log.Warnf("filter [%v] failed to release, err: %v", p.Name(), err)
			}
		}
	}
}

func (procs *Processors) Process(ctx *Context) error {

	if !procs.SkipCatchError {
		defer func() {
			if !global.Env().IsDebug {
				if r := recover(); r != nil {
					var err string
					switch r.(type) {
					case error:
						err = r.(error).Error()
					case runtime.Error:
						err = r.(runtime.Error).Error()
					case string:
						err = r.(string)
					}
					log.Errorf("internal error on pipeline:%v, %v", procs.String(), err)
					ctx.Failed(errors.Errorf("internal error on pipeline:%v, %v", procs.String(), err))
				}
			}
		}()
	}

	for stepIdx, p := range procs.List {
		// Single-owner rule: once the current record has left the batch
		// (dropped, or delivered to a sink that now owns it), the rest of
		// this chain must not touch it — writes here race with the
		// receiver (e.g. a lane subscriber encoding the same record), and
		// a second sink would double-deliver. Outside a record scope the
		// check is inert.
		if _, ok := CurrentRecord(ctx); ok && RecordLeft(ctx) {
			// no step event for a skipped successor: it never ran, and the
			// delivery step itself already tells the terminal story — the
			// flat counter keeps the skip rate visible
			stats.Increment("pipeline", ctx.Config.Name, "processor", p.Name(), "total_skipped")
			ctx.AddFlowProcess("skipped")
			return nil
		}

		if !ctx.ShouldContinue() {
			if global.Env().IsDebug {
				log.Debugf("filter [%v] not continued", p.Name())
			}
			ctx.AddFlowProcess("skipped")
			return nil
		}

		if ctx.IsCanceled() {
			if global.Env().IsDebug {
				log.Debugf("filter [%v] canceled", p.Name())
			}
			ctx.AddFlowProcess("canceled")
			return nil
		}

		// Scope derivation for observability: the same loop drives batch
		// chains and for_each/lane_consumer record sub-chains; the current
		// record's presence distinguishes them.
		scope := ScopeInfo{Kind: ScopeBatch}
		if _, hasRec := CurrentRecord(ctx); hasRec {
			scope = ScopeInfo{Kind: ScopeRecord}
		}

		// Snapshot the flow trace: the async logger formats log params on
		// another goroutine while AddFlowProcess below keeps appending to
		// the same backing array — pass a copy, never the live slice.
		// Debug-gated: the per-step copy sits on the hot path (every
		// record × every processor) and must cost nothing when trace
		// logging is off.
		if global.Env().IsDebug {
			flowTrace := append([]string(nil), ctx.processHistory...)
			log.Trace("pipeline: ", ctx.Config.Name, ", start processing:", flowTrace, "->", p.Name())
		}

		ctx.AddFlowProcess(p.Name())
		start := time.Now()
		err := p.Process(ctx)
		// Per-processor call stats (stats "pipeline" category, flat key =
		// pipeline.processor.metric): source for the rate/error/latency of
		// the processing stage under chain pressure. Stats writes are
		// buffered, safe on the hot path.
		stats.Increment("pipeline", ctx.Config.Name, "processor", p.Name(), "total_process")
		stats.IncrementBy("pipeline", "processor_cost."+ctx.Config.Name+"."+p.Name(), time.Since(start).Microseconds())
		//event, err = p.Filter(filterCfg,ctx)
		if err != nil {
			stats.Increment("pipeline", ctx.Config.Name, "processor", p.Name(), "total_error")
			log.Error("error on processing:", p.Name(), ",", err)
			if hasObservers() {
				emitStep(&StepEvent{
					Pipeline: ctx.Config.Name, Step: stepIdx, Processor: p.Name(),
					Scope: scope, Duration: time.Since(start),
					Outcome: OutcomeError, Err: err.Error(),
				}, ctx)
			}
			return err
		}
		if hasObservers() {
			// delivery reclassifies the step: a successful sink handoff is
			// a terminal success, not a plain ok (flight recorder retains
			// it; stats rows surface it as last_outcome)
			outcome := OutcomeOK
			if _, hasRec := CurrentRecord(ctx); hasRec && IsDelivered(ctx) {
				outcome = OutcomeDelivered
			}
			emitStep(&StepEvent{
				Pipeline: ctx.Config.Name, Step: stepIdx, Processor: p.Name(),
				Scope: scope, Duration: time.Since(start),
				Outcome: outcome,
			}, ctx)
		}
		//if event == nil {
		//	// Drop.
		//	return nil, nil
		//}
	}
	return nil
}

func (procs *Processors) Name() string {
	return "filters"
}

func (procs *Processors) String() string {
	var s []string
	for _, p := range procs.List {
		s = append(s, p.Name())
	}
	return strings.Join(s, ", ")
}
