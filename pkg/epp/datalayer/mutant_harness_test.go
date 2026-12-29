package datalayer

import (
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/types"

	fwkdl "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/datalayer"
	fwkplugin "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/plugin"
	fwksched "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/scheduling"
	"github.com/llm-d/llm-d-router/pkg/epp/metrics"
)

func mutEndpoint() fwksched.Endpoint {
	attrs := fwkdl.NewAttributes()
	attrs.Put(consumedKey, cloneableStr("consumed-value"))
	attrs.Put(undeclaredKey, cloneableStr("secret"))
	return fwksched.NewEndpoint(&fwkdl.EndpointMetadata{ID: types.NamespacedName{Namespace: "ns", Name: "ep"}}, &fwkdl.Metrics{}, attrs)
}

func mutPlug(name string, produces, consumes fwkplugin.DataKey) *producerConsumerPlugin {
	p := &producerConsumerPlugin{}
	p.name = name
	p.produces = map[fwkplugin.DataKey]any{produces: nil}
	p.consumes = &fwkplugin.DataDependencies{Optional: map[fwkplugin.DataKey]any{consumes: nil}}
	RegisterScopeSpecs([]fwkplugin.Plugin{p})
	return p
}

// BenchmarkScopeBufferMutantHarness runs the M1-M6 killing assertions once
// and fails listing every check that did not hold. Overlay only.
func BenchmarkScopeBufferMutantHarness(b *testing.B) {
	var fails []string
	check := func(name string, ok bool) {
		if !ok {
			fails = append(fails, name)
		}
	}
	logger := logr.Discard()

	// C1/M1 retained copy fails closed after move.
	{
		plug := mutPlug("mut-c1", producedKey, consumedKey)
		ep := mutEndpoint()
		var buf ScopeBuffer
		scoped, _ := buf.Scope(logger, "Scorer", plug, []fwksched.Endpoint{ep})
		retained := *scoped[0].(*ScopedEndpoint)
		_, _ = buf.Scope(logger, "Scorer", plug, []fwksched.Endpoint{ep})
		retained.Put(producedKey, cloneableStr("stale"))
		_, found := ep.Get(producedKey)
		_, got := retained.Get(consumedKey)
		check("C1-retained-copy", !found && !got)
	}
	// C2/M2 spec-before-generation window: retained copy must never write
	// the next plugin's key while initScope hammers.
	{
		first := mutPlug("mut-c2-first", producedKey, consumedKey)
		second := mutPlug("mut-c2-second", undeclaredKey, undeclaredKey)
		ep := mutEndpoint()
		var buf ScopeBuffer
		scoped, _ := buf.Scope(logger, "Scorer", first, []fwksched.Endpoint{ep})
		retained := *scoped[0].(*ScopedEndpoint)
		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				retained.Put(undeclaredKey, cloneableStr("window"))
			}
		}()
		for i := 0; i < 3000; i++ {
			_, _ = buf.Scope(logger, "Scorer", second, []fwksched.Endpoint{ep})
			runtime.Gosched()
			_, _ = buf.Scope(logger, "Scorer", first, []fwksched.Endpoint{ep})
			runtime.Gosched()
		}
		close(stop)
		wg.Wait()
		v, _ := ep.Get(undeclaredKey)
		check("C2-init-order-window", v == cloneableStr("secret"))
	}
	// C3/M3 retained scoped-request pointer fails closed.
	{
		first := mutPlug("mut-c3-first", producedKey, consumedKey)
		second := mutPlug("mut-c3-second", undeclaredKey, undeclaredKey)
		ep := mutEndpoint()
		req := &fwksched.InferenceRequest{RequestID: "req"}
		req.PutAttribute(undeclaredKey, "secret")
		var buf ScopeBuffer
		scopedReq, _, _ := buf.ScopeInvocation(logger, "Scorer", first, req, []fwksched.Endpoint{ep})
		_, _, _ = buf.ScopeInvocation(logger, "Scorer", second, req, []fwksched.Endpoint{ep})
		scopedReq.PutAttribute(undeclaredKey, "overwritten")
		_, found := scopedReq.GetAttribute(undeclaredKey)
		v, _ := req.GetAttribute(undeclaredKey)
		check("C3-retained-req-pointer", !found && v == "secret")
	}
	// C4/M4 detached survives buffer reset.
	{
		plug := mutPlug("mut-c4", producedKey, consumedKey)
		ep := mutEndpoint()
		req := &fwksched.InferenceRequest{RequestID: "req"}
		var buf ScopeBuffer
		_, scoped, violations := buf.ScopeInvocationDetached(logger, "DataProducer", plug, req, []fwksched.Endpoint{ep})
		buf = ScopeBuffer{}
		scoped[0].Put(undeclaredKey, cloneableStr("overwritten"))
		v, _ := ep.Get(undeclaredKey)
		check("C4-detached-reset", v == cloneableStr("secret") && violations.Write() != nil)
	}
	// C5/M5 stale reject records nothing (direct, same package).
	{
		plug := mutPlug("mut-c5", producedKey, consumedKey)
		ep := mutEndpoint()
		var buf ScopeBuffer
		_, _ = buf.Scope(logger, "Scorer", plug, []fwksched.Endpoint{ep})
		staleGen := uint64(buf.generation)
		_, violations := buf.Scope(logger, "Scorer", plug, []fwksched.Endpoint{ep})
		buf.scope.reject(metrics.DataScopeAccessWrite, undeclaredKey, staleGen, "wrote undeclared DataKey %q; add it to Produces()")
		check("C5-stale-reject", violations.Write() == nil)
	}
	// C6/M6 Owns rejects stale copy.
	{
		plug := mutPlug("mut-c6", producedKey, consumedKey)
		ep := mutEndpoint()
		var buf ScopeBuffer
		scoped, _ := buf.Scope(logger, "Scorer", plug, []fwksched.Endpoint{ep})
		stale := *scoped[0].(*ScopedEndpoint)
		_, _ = buf.Scope(logger, "Scorer", plug, []fwksched.Endpoint{ep})
		check("C6-owns-generation", !buf.Owns(&stale))
	}
	if len(fails) > 0 {
		b.Fatalf("MUTANT-HARNESS-FAIL %s", strings.Join(fails, ","))
	}
	b.Log("MUTANT-HARNESS-PASS all C1-C6")
	for i := 0; i < b.N; i++ {
	}
}
