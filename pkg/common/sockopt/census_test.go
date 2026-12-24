/*
Copyright 2026 The llm-d Authors.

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

package sockopt_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// Listener/dialer census . Every production bind/dial site must be
// classified here with its TCP_USER_TIMEOUT safety rationale. A new site, a
// removed site, or a wired site losing sockopt.Control fails this test in
// ordinary unit CI -- no sockets, no Linux, deterministic.
//
// Classes:
//
//	wired        Control: sockopt.Control (30s dead-peer bound)
//	metrics      metrics/health listener; follow-up slice, low risk
//	composed     Control already owned by another guard (SSRF); needs composition
//	library      dialer owned by grpc-go; keepalive is the bound, not Control
var census = map[string]string{
	// listeners
	"pkg/coordinator/server/server.go#ListenConfig[0]":                                     "wired",
	"pkg/coordinator/server/server.go#sockopt.Listen[0]":                                   "wired",
	"pkg/epp/framework/plugins/datalayer/cross_plugin/p2p/p2p_syncer.go#sockopt.Listen[0]": "wired",
	"pkg/epp/server/runserver.go#sockopt.Listen[0]":                                        "wired",
	"pkg/sidecar/proxy/proxy_helpers.go#sockopt.Listen[0]":                                 "wired",
	"pkg/sidecar/proxy/dns_metrics.go#net.Listen[0]":                                       "metrics",
	"internal/runnable/grpc.go#net.Listen[0]":                                              "metrics health grpc",
	"cmd/coordinator/main.go#ListenAndServeTLS[0]":                                         "metrics",
	"cmd/coordinator/main.go#ListenAndServe[0]":                                            "metrics",
	"cmd/coordinator/main.go#ListenAndServe[1]":                                            "metrics",
	"cmd/epp/runner/runner.go#ListenAndServe[0]":                                           "metrics",
	"cmd/router/serve.go#ListenAndServe[0]":                                                "indirect wired coordinator server",
	"cmd/router/serve.go#ListenAndServe[1]":                                                "metrics",
	// dialers
	"pkg/coordinator/gateway/client.go#Dialer[0]":                                          "wired",
	"pkg/coordinator/steps/render.go#Dialer[0]":                                            "wired",
	"cmd/router/config.go#Dialer[0]":                                                       "wired",
	"pkg/epp/framework/plugins/datalayer/source/http/client.go#Dialer[0]":                  "wired",
	"pkg/coordinator/steps/replace_media_urls.go#Dialer[0]":                                "composed SSRF dialControl",
	"pkg/epp/framework/plugins/datalayer/cross_plugin/p2p/p2p_syncer.go#grpc.NewClient[0]": "library",
	"pkg/epp/framework/plugins/datalayer/source/kvevents/server_info.go#grpc.NewClient[0]": "library",
}

func TestListenerDialerCensus(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	found := map[string]bool{} // key -> wired
	counts := map[string]int{}
	fset := token.NewFileSet()
	for _, dir := range []string{"pkg", "cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			if strings.Contains(rel, "grpctest") || strings.HasPrefix(rel, filepath.Join("pkg", "common", "sockopt")) {
				return nil // test helper, not a production bind site
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if !strings.Contains(string(src), "Listen") && !strings.Contains(string(src), "Dialer") && !strings.Contains(string(src), "grpc.NewClient") {
				return nil
			}
			f, err := parser.ParseFile(fset, path, src, 0)
			if err != nil {
				return err
			}
			ast.Inspect(f, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.CompositeLit:
					sel, ok := x.Type.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					kind := sel.Sel.Name
					if kind != "ListenConfig" && kind != "Dialer" {
						return true
					}
					wired := false
					for _, el := range x.Elts {
						kv, ok := el.(*ast.KeyValueExpr)
						if ok && fmt.Sprint(kv.Key) == "Control" {
							if s, ok := kv.Value.(*ast.SelectorExpr); ok && s.Sel.Name == "Control" {
								wired = true
							}
						}
					}
					key := fmt.Sprintf("%s#%s[%d]", rel, kind, counts[rel+"#"+kind])
					counts[rel+"#"+kind]++
					found[key] = wired
				case *ast.CallExpr:
					sel, ok := x.Fun.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					name := sel.Sel.Name
					kind := ""
					switch name {
					case "Listen", "ListenPacket":
						if id, ok := sel.X.(*ast.Ident); ok && id.Name == "net" {
							kind = "net." + name
						}
						if id, ok := sel.X.(*ast.Ident); ok && id.Name == "sockopt" {
							kind = "sockopt.Listen"
						}
					case "ListenAndServe", "ListenAndServeTLS":
						kind = name
					case "NewClient":
						if id, ok := sel.X.(*ast.Ident); ok && id.Name == "grpc" {
							kind = "grpc.NewClient"
						}
					}
					if kind == "" {
						return true
					}
					key := fmt.Sprintf("%s#%s[%d]", rel, kind, counts[rel+"#"+kind])
					counts[rel+"#"+kind]++
					found[key] = kind == "sockopt.Listen"
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	keys := make([]string, 0, len(found))
	for k := range found {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		class, ok := census[k]
		if !ok {
			t.Errorf("unclassified bind/dial site %s (wired=%v): add to census with safety rationale", k, found[k])
			continue
		}
		if class == "wired" && !found[k] {
			t.Errorf("%s classified wired but sockopt.Control missing", k)
		}
		if class != "wired" && found[k] {
			t.Errorf("%s now wired: update census class from %q", k, class)
		}
		t.Logf("%-90s %s", k, class)
	}
	for k := range census {
		if _, ok := found[k]; !ok {
			t.Errorf("census site %s no longer exists: update census", k)
		}
	}
}
