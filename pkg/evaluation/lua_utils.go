/*
Copyright 2026. projectsveltos.io. All rights reserved.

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

package evaluation

import (
	"runtime"
	"strings"
	"sync"

	lua "github.com/yuin/gopher-lua"
	"github.com/yuin/gopher-lua/parse"

	sveltoslua "github.com/projectsveltos/libsveltos/lib/lua"
)

const (
	// LuaGCObjectThreshold is the number of objects handed to Lua during one evaluation above
	// which a garbage collection is forced once the evaluation is over. Below it the garbage
	// is small and the Go runtime collects it on its own schedule. A forced collection scans
	// the whole heap, so doing it for every small evaluation costs more than it saves.
	LuaGCObjectThreshold = 100
)

// collectGarbageIfLarge forces a garbage collection if numObjects, the number of objects passed
// to Lua during an evaluation, is above LuaGCObjectThreshold.
func collectGarbageIfLarge(numObjects int) {
	if numObjects > LuaGCObjectThreshold {
		runtime.GC()
	}
}

// initializeLuaPools sets up all distinct pools. They belong to the manager, not to the package,
// so that the managers of several clusters in the same process never replace each other's pools.
func (m *manager) initializeLuaPools(registrySize, callStackSize int) {
	// Helper to create a pool with the same base configuration
	newPool := func() *sync.Pool {
		return &sync.Pool{
			New: func() interface{} {
				// Scripts come from Sveltos resources: use a sandboxed state, so they cannot read
				// files or environment variables of the pod (no io, os limited to time functions)
				l := sveltoslua.NewSandboxedState(lua.Options{
					RegistrySize:  registrySize,
					CallStackSize: callStackSize,
				})
				// Pre-load your custom modules
				sveltoslua.LoadModulesAndRegisterMethods(l)
				return l
			},
		}
	}

	m.classifierLuaPool = newPool()
	m.eventSourceLuaPool = newPool()
	m.healthCheckLuaPool = newPool()
}

func compileLua(source string) (*lua.FunctionProto, error) {
	// 1. Parse the string into an AST (Abstract Syntax Tree)
	chunk, err := parse.Parse(strings.NewReader(source), "<string>")
	if err != nil {
		return nil, err
	}

	// 2. Compile the AST into a FunctionProto (Bytecode)
	// This is the heavy lifting that you only want to do ONCE.
	proto, err := lua.Compile(chunk, source)
	if err != nil {
		return nil, err
	}

	return proto, nil
}
