package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"

	"github.com/hortonworks/cloud-haunter/utils"

	"github.com/hortonworks/cloud-haunter/action"
	"github.com/hortonworks/cloud-haunter/aws"
	"github.com/hortonworks/cloud-haunter/azure"
	"github.com/hortonworks/cloud-haunter/config"
	"github.com/hortonworks/cloud-haunter/filter"
	"github.com/hortonworks/cloud-haunter/gcp"
	"github.com/hortonworks/cloud-haunter/operation"
	"github.com/hortonworks/cloud-haunter/slack"
	"github.com/hortonworks/cloud-haunter/types"
	log "github.com/sirupsen/logrus"
)

// Version is the application version, injected at link time via -ldflags.
var Version string

func main() {
	defer func() {
		if r := recover(); r != nil {
			reportPanic(r)
			os.Exit(1)
		}
	}()

	help := flag.Bool("h", false, "print help")
	opType := flag.String("o", "", "type of operation")
	filterTypes := flag.String("f", "", "type of filters")
	actionType := flag.String("a", "log", "type of action")
	cloudTypes := flag.String("c", "", "type of clouds")
	filterConfigLoc := flag.String("fc", "", "filterConfig YAML")
	dryRun := flag.Bool("d", false, "dry run")
	verbose := flag.Bool("v", false, "verbose")
	ignoreLabelDisabled := flag.Bool("i", false, "disable ignore label")
	exactMatchOwner := flag.Bool("e", false, "exact match owner")
	excludedAwsRegions := flag.String("excludeAwsRegion", "", "comma separated list of AWS regions to exclude")
	logFilePath := flag.String("logFile", "run.log", "file the log of the run is written to, in addition to the console; empty disables it")

	flag.Parse()

	// -h does not run anything, so it keeps the log of the previous run
	if !*help && *logFilePath != "" {
		// the log file is an extra, the run goes on with the console only
		if err := logToFile(*logFilePath); err != nil {
			log.Warnf("[MAIN] Failed to open the log file %s, logging to the console only: %s", *logFilePath, err.Error())
		}
	}

	awsExcludedRegions := parseRegionsStr(*excludedAwsRegions)

	if *verbose {
		log.SetLevel(log.DebugLevel)
	}
	if *dryRun {
		log.Warn("We are in dry run mode.")
	}
	var filterConfig types.IFilterConfig
	if filterConfigLoc != nil && len(*filterConfigLoc) != 0 {
		var err error
		filterConfig, err = utils.LoadFilterConfig(*filterConfigLoc)
		if err != nil {
			log.Warnf("[UTIL] Failed to load %s as V1 filter config, trying as V2. Error: %s", *filterConfigLoc, err.Error())
			filterConfig, err = utils.LoadFilterConfigV2(*filterConfigLoc)
			if err != nil {
				panic("Unable to parse filter configuration: " + err.Error())
			}
		}
	}

	cfg := &config.Config{
		FilterConfig:          filterConfig,
		IgnoreLabel:           config.DefaultIgnoreLabel,
		OwnerLabel:            config.DefaultOwnerLabel,
		IgnoreLabelDisabled:   *ignoreLabelDisabled,
		ExactMatchOwner:       *exactMatchOwner,
		DryRun:                *dryRun,
		ResourceGroupingLabel: config.DefaultResourceGroupingLabel,
		AwsExcludedRegions:    awsExcludedRegions,
		CloudProviders:        make(map[types.CloudType]func() types.CloudProvider),
		Dispatchers:           make(map[string]types.Dispatcher),
	}
	if err := cfg.LoadEnv(); err != nil {
		log.Fatalf("[MAIN] Invalid configuration: %s", err.Error())
	}
	operations, filters, actions := registerComponents(cfg)

	if *help {
		printHelp(operations, filters, actions)
		os.Exit(0)
	}

	var op *types.OpType
	for i := range operations {
		if i.String() == *opType {
			op = &i
			break
		}
	}
	if op == nil {
		panic("Operation is not found.")
	}

	matchedFilters, filterNames, err := selectFilters(filters, *filterTypes)
	if err != nil {
		panic(err.Error())
	}

	var action types.Action
	for t, a := range actions {
		if t.String() == *actionType {
			action = a
			break
		}
	}
	if action == nil {
		panic("Action is not found.")
	}

	var clouds []types.CloudType
	selectedClouds := utils.SplitListToMap(*cloudTypes)
	for t := range cfg.CloudProviders {
		_, ok := selectedClouds[t.String()]
		if len(selectedClouds) == 0 || ok {
			clouds = append(clouds, t)
		} else {
			delete(cfg.CloudProviders, t)
		}
	}
	if len(clouds) == 0 {
		panic("Cloud provider not found.")
	}

	items, err := operations[*op].Execute(clouds)
	if err != nil {
		log.Fatalf("[MAIN] Operation %s failed: %s", op.String(), err.Error())
	}
	for _, filter := range matchedFilters {
		items, err = filter.Execute(items)
		if err != nil {
			log.Fatalf("[MAIN] Filter failed: %s", err.Error())
		}
	}
	if err := action.Execute(*op, filterNames, items); err != nil {
		log.Fatalf("[MAIN] Action %s failed: %s", *actionType, err.Error())
	}
	log.Info("Action completed.")
}

// reportPanic logs a panic recovered in main. A runtime error (e.g. a nil dereference) is a bug, so its stack trace is
// written after it, raw, because logrus would quote the multi-line trace into a single line. The other panics are usage
// errors, e.g. an unknown operation, and are logged without a trace.
func reportPanic(r any) {
	log.Error(r)
	if _, isBug := r.(runtime.Error); isBug {
		_, _ = log.StandardLogger().Out.Write(debug.Stack())
	}
}

// logToFile writes the log to the file at path as well as to stderr. The file is truncated, so it holds the log of
// this run only. A crash (an unrecovered panic in any goroutine) is written to the file too, so the file shows why a
// run stopped. Writes to the file are not buffered, so nothing is lost when the run exits through os.Exit.
// Colors are disabled, so the file has no escape codes; the console gets the same plain lines.
func logToFile(path string) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	if err := debug.SetCrashOutput(file, debug.CrashOptions{}); err != nil {
		_ = file.Close()
		return err
	}
	log.SetFormatter(&log.TextFormatter{DisableColors: true})
	// the console comes first: io.MultiWriter stops at the first failing writer, so a file that can't be written
	// (e.g. disk full) doesn't blank the console; a broken stderr pipe ends the process anyway (SIGPIPE)
	log.SetOutput(io.MultiWriter(os.Stderr, file))
	return nil
}

// selectFilters returns the filters named in the comma separated list, in the given order. Names are trimmed and
// case-insensitive. An unknown name is an error, so a typo cannot silently drop a restriction.
func selectFilters(filters map[types.FilterType]types.Filter, list string) ([]types.Filter, []types.FilterType, error) {
	var matchedFilters []types.Filter
	var filterNames []types.FilterType
	var unknownNames []string
	selected := map[types.FilterType]bool{}
	for _, name := range strings.Split(list, ",") {
		name = strings.TrimSpace(name)
		if len(name) == 0 {
			continue
		}
		filterType := types.FilterType(strings.ToLower(name))
		filter, ok := filters[filterType]
		switch {
		case !ok:
			unknownNames = append(unknownNames, name)
		case !selected[filterType]:
			selected[filterType] = true
			matchedFilters = append(matchedFilters, filter)
			filterNames = append(filterNames, filterType)
		}
	}
	if len(unknownNames) > 0 {
		return nil, nil, fmt.Errorf("filter is not found: %s", strings.Join(unknownNames, ", "))
	}
	return matchedFilters, filterNames, nil
}

// registerComponents wires the available cloud providers, dispatchers, actions,
// operations and filters, injecting the shared cfg into each. Providers and the
// Slack dispatcher register themselves into cfg.CloudProviders / cfg.Dispatchers;
// the actions, operations and filters are returned as local registries that main
// owns. This inverts the previous pattern where each package registered itself
// from an init() function and read global state directly, keeping the mapping
// explicit and in one place.
func registerComponents(cfg *config.Config) (
	map[types.OpType]types.Operation,
	map[types.FilterType]types.Filter,
	map[types.ActionType]types.Action,
) {
	aws.Register(cfg)
	azure.Register(cfg)
	gcp.Register(cfg)
	slack.Register(cfg)

	actions := map[types.ActionType]types.Action{
		types.LogAction:                action.NewLog(cfg),
		types.Json:                     action.NewJSON(cfg),
		types.StopAction:               action.NewStop(cfg),
		types.TerminationAction:        action.NewTermination(cfg),
		types.NotificationAction:       action.NewNotification(cfg),
		types.CloudItemsReportAction:   action.NewCloudItemsReport(),
		types.CleanupAction:            action.NewCleanup(cfg),
		types.BudgetNotificationAction: action.NewBudgetNotification(cfg),
	}

	operations := map[types.OpType]types.Operation{
		types.Instances:         operation.NewInstances(cfg),
		types.CloudAccess:       operation.NewAccess(cfg),
		types.Databases:         operation.NewDatabases(cfg),
		types.Disks:             operation.NewDisks(cfg),
		types.Images:            operation.NewImages(cfg),
		types.ReadImages:        operation.NewReadImages(),
		types.Stacks:            operation.NewStacks(cfg),
		types.Alerts:            operation.NewAlerts(cfg),
		types.Storages:          operation.NewStorages(cfg),
		types.Resources:         operation.NewResources(cfg),
		types.BillableResources: operation.NewBillableResources(cfg),
	}

	filters := map[types.FilterType]types.Filter{
		types.OwnerlessFilter:   filter.NewOwnerless(cfg),
		types.RunningFilter:     filter.NewRunning(cfg),
		types.StoppedFilter:     filter.NewStopped(cfg),
		types.FailedFilter:      filter.NewFailed(cfg),
		types.UnusedFilter:      filter.NewUnused(cfg),
		types.MatchFilter:       filter.NewMatch(cfg),
		types.NoMatchFilter:     filter.NewNoMatch(cfg),
		types.LongRunningFilter: filter.NewLongRunning(cfg),
		types.OldAccessFilter:   filter.NewOldAccess(cfg),
		types.IgnoredFilter:     filter.NewIgnored(cfg),
	}

	return operations, filters, actions
}

// should be kept in sync with README.md
func printHelp(operations map[types.OpType]types.Operation, filters map[types.FilterType]types.Filter, actions map[types.ActionType]types.Action) {
	println(`NAME:
   Cloud Haunter
USAGE:
   ch -o=operation -a=action [-f=filter1,filter2] [-c=cloud1,cloud2]
VERSION:`)
	println("   " + Version)
	println(`
AUTHOR(S):
   Hortonworks
OPERATIONS:`)
	for _, o := range getSortedOperations(operations) {
		println("\t-o " + o)
	}
	println("FILTERS:")
	for _, f := range getSortedFilters(filters) {
		println("\t-f " + f)
	}
	println("ACTIONS:")
	for _, a := range getSortedActions(actions) {
		println("\t-a " + a)
	}
	println("CLOUDS:")
	println("\t-c AWS")
	println("\t-c AZURE")
	println("\t-c GCP")
	println("FILTER_CONFIG:\n\t-fc=/location/of/filter/config.yml")
	println("DRY RUN:\n\t-d")
	println("VERBOSE:\n\t-v")
	println("DISABLE_IGNORE_LABEL:\n\t-i")
	println("EXACT_MATCH_OWNERS:\n\t-e")
	println("EXCLUDE AWS REGIONS:\n\t-excludeAwsRegion")
	println("LOG FILE (default: run.log, empty disables it):\n\t-logFile=/location/of/run.log")
	println("HELP:\n\t-h")
}

func getSortedOperations(operations map[types.OpType]types.Operation) []string {
	names := []string{}
	for ot := range operations {
		names = append(names, string(ot))
	}
	sort.Strings(names)
	return names
}

func getSortedFilters(filters map[types.FilterType]types.Filter) []string {
	names := []string{}
	for f := range filters {
		names = append(names, string(f))
	}
	sort.Strings(names)
	return names
}

func getSortedActions(actions map[types.ActionType]types.Action) []string {
	names := []string{}
	for a := range actions {
		names = append(names, string(a))
	}
	sort.Strings(names)
	return names
}

func parseRegionsStr(regionsStr string) map[string]bool {
	excluded := make(map[string]bool)
	for _, item := range strings.Split(regionsStr, ",") {
		excluded[strings.ToLower(item)] = true
	}
	return excluded
}
