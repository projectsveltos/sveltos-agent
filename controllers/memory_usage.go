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

package controllers

import (
	"context"
	"os"
	"runtime"
	"runtime/debug"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/resource"

	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
)

const (
	mebibytesBytes = uint64(1 << 20)
	// memoryLimitCoefficient is the percentage of container memory Go is allowed to use.
	// We use 80% to leave room for stack space and non-heap overhead.
	memoryLimitCoefficient = 0.75
)

// PrintMemUsage logs memory stats and configures GOMEMLIMIT based on environment variables.
func PrintMemUsage(ctx context.Context, logger logr.Logger) {
	limitStr := os.Getenv("TOTAL_MEMORY_LIMIT")
	limitBytes := parseBytes(limitStr)

	// Only set the limit if we successfully parsed a value > 0
	if limitBytes > 0 {
		aggressiveLimit := int64(float64(limitBytes) * memoryLimitCoefficient)
		debug.SetMemoryLimit(aggressiveLimit)

		// Fix G115: Explicitly check or cast safely
		// Since we already checked limitBytes > 0, we can safely cast.
		// We use a local variable to make the safety clear to the linter.
		uLimitBytes := uint64(limitBytes)

		var goLimitMiB uint64
		if aggressiveLimit > 0 {
			goLimitMiB = bToMb(uint64(aggressiveLimit))
		}

		logger.V(logs.LogDebug).Info("configured GOMEMLIMIT",
			"container_limit_mib", bToMb(uLimitBytes),
			"go_limit_mib", goLimitMiB)
	}

	const five = 5
	ticker := time.NewTicker(five * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			logger.Info("stopping memory usage printer")
			return
		case <-ticker.C:
			var m runtime.MemStats
			runtime.ReadMemStats(&m)

			logger.V(logs.LogInfo).Info("memory stats",
				"Alloc_MiB", bToMb(m.Alloc),
				"TotalAlloc_MiB", bToMb(m.TotalAlloc),
				"Sys_MiB", bToMb(m.Sys),
				"NumGC", m.NumGC)
		}
	}
}

func bToMb(b uint64) uint64 {
	return b / mebibytesBytes
}

func parseBytes(value string) int64 {
	if value == "" {
		return 0
	}

	// ParseQuantity handles suffixes like 512Mi, 1Gi, and raw byte strings from resourceFieldRef
	quantity, err := resource.ParseQuantity(value)
	if err != nil {
		return 0
	}

	return quantity.Value()
}
