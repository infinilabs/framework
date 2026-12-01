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

package pipeline

import (
	"time"

	"infini.sh/framework/core/stats"
)

func runSync(job *Job, ctx *Context) {

	if job.onFailure != nil {
		defer job.onFailure.Process(ctx)
	}

	for _, task := range job.tasks {

		// Single-owner rule: once the current record has left the batch
		// (dropped, or delivered to a sink that now owns it), the
		// remaining processors of this chain must not touch it — a write
		// here races with the receiver (e.g. a lane subscriber encoding
		// the same record). Outside a record scope the check is inert.
		// Same observability contract as Processors.Process: the flat
		// counter keeps the skip rate visible, the flow trace marks the
		// step as skipped.
		if _, ok := CurrentRecord(ctx); ok && RecordLeft(ctx) {
			stats.Increment("pipeline", ctx.Config.Name, "processor", task.Name(), "total_skipped")
			ctx.AddFlowProcess("skipped")
			break
		}

		// per-step timing/error snapshot for pipeline observability
		// (document run timelines); see Context.AddStepStat
		started := time.Now()
		err := task.Process(ctx)
		ctx.AddStepStat(task.Name(), time.Since(started), err)
	}

	if job.onComplete != nil {
		for _, v := range job.onComplete {
			v.Process(ctx)
		}
	}

}
