package temporal

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	temporalService "github.com/flexprice/flexprice/internal/temporal/service"
	cronWorkflows "github.com/flexprice/flexprice/internal/temporal/workflows/cron"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

func TestTemporalScheduleSetupWorkflowsRegistered(t *testing.T) {
	// Build registration with zero-valued activity receivers. Method values are bound
	// but never invoked, so this exercises the worker config without external services.
	builder := reflect.ValueOf(buildWorkerConfig)
	args := make([]reflect.Value, builder.Type().NumIn())
	for i := 1; i < len(args); i++ {
		require.Equal(t, reflect.Ptr, builder.Type().In(i).Kind())
		args[i] = reflect.New(builder.Type().In(i).Elem())
	}
	registered := make(map[types.TemporalTaskQueue][]string)
	for _, queue := range types.GetAllTaskQueues() {
		args[0] = reflect.ValueOf(queue)
		config := builder.Call(args)[0].Interface().(WorkerConfig)
		for _, workflow := range config.Workflows {
			registered[queue] = append(registered[queue], scheduleWorkflowName(workflow))
		}
	}
	for _, cfg := range temporalService.AllTemporalScheduleConfigs() {
		t.Run(cfg.ID.String(), func(t *testing.T) {
			require.Contains(t, registered[cfg.TaskQueue], scheduleWorkflowName(cfg.Workflow),
				"schedule workflow must be registered on its configured task queue")
		})
	}
}

func TestTemporalScheduleSetupWorkflowCoverage(t *testing.T) {
	scheduled := make(map[string]struct{})
	for _, cfg := range temporalService.AllTemporalScheduleConfigs() {
		name := scheduleWorkflowName(cfg.Workflow)
		scheduled[name] = struct{}{}
	}
	manual := map[string]string{
		scheduleWorkflowName(cronWorkflows.SubscriptionBillingPeriodsWorkflow): "deprecated workflow retained for existing histories",
		scheduleWorkflowName(cronWorkflows.RevenueRecognitionBackfillWorkflow): "operator-triggered backfill for one environment",
	}
	for name, reason := range manual {
		require.NotContains(t, scheduled, name, reason)
	}

	discovered := 0
	err := filepath.WalkDir("workflows", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		for _, declaration := range file.Decls {
			fn, ok := declaration.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || !fn.Name.IsExported() || !strings.HasSuffix(fn.Name.Name, "Workflow") {
				continue
			}
			if !strings.HasPrefix(path, filepath.Join("workflows", "cron")+string(filepath.Separator)) && !strings.HasPrefix(fn.Name.Name, "Schedule") {
				continue
			}
			discovered++
			name := "github.com/flexprice/flexprice/internal/temporal/" + filepath.ToSlash(filepath.Dir(path)) + "." + fn.Name.Name
			if _, ok := manual[name]; ok {
				continue
			}
			require.Contains(t, scheduled, name,
				"add %s to AllTemporalScheduleConfigs and AllTemporalServerScheduleIDs so on-prem installs set it up at startup", path)
		}
		return nil
	})
	require.NoError(t, err)
	require.Greater(t, discovered, len(manual), "workflow discovery must find recurring workflows")
}

func scheduleWorkflowName(fn interface{}) string {
	return runtime.FuncForPC(reflect.ValueOf(fn).Pointer()).Name()
}
