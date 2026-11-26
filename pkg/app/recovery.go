/*
 * Copyright 2026 CloudWeGo Authors
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package app

import (
	"context"

	"github.com/cloudwego/hertz/internal/bytestr"
	"github.com/cloudwego/hertz/pkg/network"
	"github.com/cloudwego/hertz/pkg/protocol"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
)

// DefaultPanicResponseBody is the fixed short response body written by the
// default recovery handler when nothing has been written to the connection.
const DefaultPanicResponseBody = "Internal Server Error"

type panicValueContextKey struct{}

// ContextWithPanicValue stores the recovered panic value in a context.Context.
//
// It uses a package-private typed key, so it cannot collide with user keys
// stored through RequestContext.Set.
func ContextWithPanicValue(ctx context.Context, recovered interface{}) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, panicValueContextKey{}, recovered)
}

// PanicValueFromContext returns a panic value previously stored by
// ContextWithPanicValue, or nil.
func PanicValueFromContext(ctx context.Context) interface{} {
	if ctx == nil {
		return nil
	}
	return ctx.Value(panicValueContextKey{})
}

// ResponsePhase returns the current response lifecycle phase.
//
// The result is a read-only classification intended for recovery handlers.
// See protocol.ResponsePhase for the meaning of each phase.
func (ctx *RequestContext) ResponsePhase() protocol.ResponsePhase {
	return responsePhase(&ctx.Response)
}

func responsePhase(resp *protocol.Response) protocol.ResponsePhase {
	if resp.ConnHijacked() {
		return protocol.ResponsePhaseConnHijacked
	}
	if resp.HeaderWritten() {
		return protocol.ResponsePhaseHeaderWritten
	}

	// Compatibility for custom ExtWriters which report their own state but do
	// not set protocol.Response's commit flag.
	ew := resp.GetHijackWriter()
	for depth := 0; ew != nil && depth < 8; depth++ {
		if reporter, ok := ew.(network.HeaderWrittenReporter); ok && reporter.HeaderWritten() {
			return protocol.ResponsePhaseHeaderWritten
		}
		type unwrapper interface {
			Unwrap() network.ExtWriter
		}
		u, ok := ew.(unwrapper)
		if !ok {
			break
		}
		ew = u.Unwrap()
	}

	return protocol.ResponsePhasePending
}

// DefaultPanicResponse applies the framework's stage-aware recovery response.
//
// It is called by recovery.DefaultRecoveryHandler. Custom recovery handlers are
// not cleaned up automatically; they may call RequestContext.ResponsePhase and
// reuse this function if desired.
func DefaultPanicResponse(ctx *RequestContext) protocol.ResponsePhase {
	// A ctx.Hijack callback registered before the panic must never be issued
	// after recovery starts writing/closing the HTTP response.
	hijackPending := ctx.hijackHandler != nil
	ctx.hijackHandler = nil

	phase := ctx.ResponsePhase()

	switch phase {
	case protocol.ResponsePhaseConnHijacked:
		// The connection belongs to user code. Do not write, close, or replace
		// its writer here.
		return phase

	case protocol.ResponsePhaseHeaderWritten:
		// The status line and headers are already on the wire. The only safe
		// action is to truncate the response and close the connection.
		ctx.Abort()
		ctx.Response.SetConnectionClose()
		ctx.Response.AbortExtWriterFinalize()
		return phase

	default:
		ctx.Response.ResetForRecovery()
		ctx.Abort()
		ctx.SetStatusCode(consts.StatusInternalServerError)
		ctx.SetContentTypeBytes(bytestr.DefaultContentType)
		ctx.SetBodyString(DefaultPanicResponseBody)
		if hijackPending {
			ctx.Response.SetConnectionClose()
		}
		return phase
	}
}

// PreparePanicHandler captures the response phase before PanicHandler can
// mutate the response and cancels a Hijack callback registered before the
// panic. Committed-writer finalization is installed by FinishPanicHandler
// after PanicHandler has had a chance to write its response.
func PreparePanicHandler(ctx *RequestContext) (phase protocol.ResponsePhase, hijackPending bool) {
	phase = ctx.ResponsePhase()
	if ctx.hijackHandler != nil {
		hijackPending = true
		ctx.hijackHandler = nil
		ctx.Response.SetConnectionClose()
	}
	return phase, hijackPending
}

// FinishPanicHandler makes the response phase disposition durable after
// Engine.PanicHandler has run. The phase captured by PreparePanicHandler is
// used instead of re-classifying a response that PanicHandler may have mutated.
// It intentionally does not reset an uncommitted response: PanicHandler owns
// that response.
func FinishPanicHandler(ctx *RequestContext, phase protocol.ResponsePhase) protocol.ResponsePhase {
	switch phase {
	case protocol.ResponsePhaseConnHijacked:
		// User code owns the connection.
	case protocol.ResponsePhaseHeaderWritten:
		ctx.Response.SetConnectionClose()
		ctx.Response.AbortExtWriterFinalize()
	}
	return phase
}
