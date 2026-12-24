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

package controller

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Dropped Pod fields with unambiguous names: any production selector
// read means a consumer TrimPodForCache would starve. Adding a reader
// must either keep the field in pod_trim.go (and update this list) or
// not read it from the cache. This is the kept-set contract as a
// machine check, replacing the comment-only census.
var droppedPodFields = map[string]bool{
	"ManagedFields": true, "ContainerStatuses": true,
	"InitContainers": true, "EphemeralContainers": true,
	"InitContainerStatuses": true, "EphemeralContainerStatuses": true,
	"VolumeMounts": true, "LivenessProbe": true,
	"ReadinessProbe": true, "StartupProbe": true,
	"HostNetwork": true, "ServiceAccountName": true,
	"Tolerations": true, "QOSClass": true, "PodIPs": true,
	"HostIPs": true, "NominatedNodeName": true,
	// Dropped names with no production selector use today (verified by
	// this census passing); common names (Env, Image, Affinity,
	// Hostname, Priority) stay excluded: non-Pod types use them.
	"Volumes": true, "Resources": true, "RestartPolicy": true,
	"DNSPolicy": true, "SchedulerName": true, "Subdomain": true,
	"SecurityContext": true, "ImagePullSecrets": true,
	"WorkingDir": true, "ImagePullPolicy": true,
	"TerminationMessagePath": true, "TerminationMessagePolicy": true,
	"VolumeDevices": true, "Lifecycle": true, "Stdin": true,
	"StdinOnce": true, "TTY": true, "RuntimeClassName": true,
	"ReadinessGates": true, "HostAliases": true, "Overhead": true,
	"EnableServiceLinks": true, "PreemptionPolicy": true,
	"ActiveDeadlineSeconds": true, "ShareProcessNamespace": true,
	"ObservedGeneration": true, "StartTime": true,
}

// Dropped JSON keys read through unstructured maps (spec["volumes"]):
// selector census cannot see these, so index expressions are checked
// too. "env"/"resources" can collide with label/config maps; a hit
// there is resolved by keeping the field or renaming the map key.
var droppedPodJSONKeys = map[string]bool{
	"volumes": true, "env": true, "resources": true,
	"tolerations": true, "managedFields": true,
	"containerStatuses": true, "initContainers": true,
	"ephemeralContainers": true, "volumeMounts": true,
	"livenessProbe": true, "readinessProbe": true,
	"startupProbe": true, "affinity": true, "securityContext": true,
	"imagePullSecrets": true, "schedulerName": true,
	"serviceAccountName": true, "hostNetwork": true,
	"restartPolicy": true, "dnsPolicy": true,
}

func TestNoDroppedPodFieldConsumers(t *testing.T) {
	root := "../../.."
	fset := token.NewFileSet()
	var hits []string
	for _, dir := range []string{"pkg", "cmd", "internal"} {
		err := filepath.Walk(filepath.Join(root, dir), func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || !strings.HasSuffix(path, ".go") ||
				strings.HasSuffix(path, "_test.go") || strings.HasSuffix(path, ".pb.go") ||
				strings.Contains(path, "pod_trim") {
				return err
			}
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			ast.Inspect(f, func(n ast.Node) bool {
				switch e := n.(type) {
				case *ast.SelectorExpr:
					if droppedPodFields[e.Sel.Name] {
						hits = append(hits, fset.Position(e.Pos()).String()+" ."+e.Sel.Name)
					}
				case *ast.IndexExpr:
					if lit, ok := e.Index.(*ast.BasicLit); ok {
						if key, err := strconv.Unquote(lit.Value); err == nil && droppedPodJSONKeys[key] {
							hits = append(hits, fset.Position(e.Pos()).String()+" ["+lit.Value+"]")
						}
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(hits) > 0 {
		t.Fatalf("dropped Pod field consumers (keep field or stop reading cache):\n%s",
			strings.Join(hits, "\n"))
	}
}
