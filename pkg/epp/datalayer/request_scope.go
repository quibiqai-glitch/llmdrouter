/*
Copyright 2025 The Kubernetes Authors.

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

// Runtime confinement of a plugin's per-request attribute access, the other
// half of the endpoint confinement in endpoint_scope.go. Both read the same
// allowed-key sets, report through the same counter, and accumulate into the
// same Violations, so one invocation that misreaches on either store fails or
// is counted identically.
//
// An endpoint is confined by wrapping it, because plugins receive endpoints
// through an interface. A request is a struct, so it is confined by handing the
// plugin a shallow copy carrying the scope; the copy shares the backing store,
// so allowed writes are visible to the framework and to later plugins.

package datalayer

import (
	"github.com/go-logr/logr"

	fwkplugin "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/plugin"
	fwksched "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/scheduling"
	"github.com/llm-d/llm-d-router/pkg/epp/metrics"
)

// invocationScope is the AttributeScope stamped on a scoped request copy.
// The generation travels by value on the copy (see
// fwksched.InferenceRequest), so a copy retained past its invocation fails
// closed once a ScopeBuffer moves on, the same way a retained
// ScopedEndpoint copy does, and stamping it allocates nothing. A stale
// access records no violation: the violations it would land in belong to a
// later invocation.
func (s *invocationScope) AllowPut(key fwkplugin.DataKey, generation uint64) bool {
	allowed, active := s.checkPut(key, generation)
	if allowed || !active {
		return allowed
	}
	s.reject(metrics.DataScopeAccessWrite, key, generation,
		"wrote undeclared request attribute %q; add it to Produces()")
	return false
}

func (s *invocationScope) AllowGet(key fwkplugin.DataKey, generation uint64) bool {
	allowed, active := s.checkGet(key, generation)
	if allowed || !active {
		return allowed
	}
	s.reject(metrics.DataScopeAccessRead, key, generation,
		"read undeclared request attribute %q; add it to Consumes()")
	return false
}

func (s *invocationScope) Declares(key fwkplugin.DataKey, generation uint64) bool {
	allowed, _ := s.checkGet(key, generation)
	return allowed
}

// ScopeRequest confines a plugin's request-attribute access for one invocation
// of extensionPoint. Use it where the plugin receives no endpoints; where it
// receives both, ScopeInvocation reports the two halves together.
func ScopeRequest(logger logr.Logger, extensionPoint string, plugin fwkplugin.Plugin,
	request *fwksched.InferenceRequest) (*fwksched.InferenceRequest, *Violations) {
	if request == nil {
		return nil, &Violations{}
	}
	scope := newInvocationScope(logger, extensionPoint, plugin)
	return request.WithAttributeScope(scope, 0), &scope.violations
}

// ScopeInvocation confines both stores a plugin reaches during one invocation
// under a single Violations, so a caller with an error return fails the request
// on the first rejected write wherever it happened.
func ScopeInvocation(logger logr.Logger, extensionPoint string, plugin fwkplugin.Plugin,
	request *fwksched.InferenceRequest, endpoints []fwksched.Endpoint) (*fwksched.InferenceRequest, []fwksched.Endpoint, *Violations) {
	scope := newInvocationScope(logger, extensionPoint, plugin)
	var scopedReq *fwksched.InferenceRequest
	if request != nil {
		scopedReq = request.WithAttributeScope(scope, 0)
	}
	return scopedReq, wrapEndpoints(scope, endpoints), &scope.violations
}
