package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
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
	// Declared before the deferred recover, so a panic is recorded once the error log is open.
	var errorLog *types.ErrorLog
	var errorLogFile *os.File
	defer func() {
		if r := recover(); r != nil {
			exitWithError(errorLog, errorLogFile, fmt.Errorf("%v", r))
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
	errorLogPath := flag.String("error-log-path", "error.log", "path of the error log, the problems of the run are written to it")

	flag.Parse()

	if !*help {
		file, err := openErrorLog(*errorLogPath)
		if err != nil {
			exitWithError(nil, nil, fmt.Errorf("Failed to open the error log: %w", err))
		}
		errorLogFile = file
		errorLog = types.NewErrorLog(file)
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
				exitWithError(errorLog, errorLogFile, fmt.Errorf("Unable to parse filter configuration: %w", err))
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
		ErrorLog:              errorLog,
	}
	if err := cfg.LoadEnv(); err != nil {
		exitWithError(errorLog, errorLogFile, fmt.Errorf("Invalid configuration: %w", err))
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
		exitWithError(errorLog, errorLogFile, errors.New("Operation is not found."))
	}

	matchedFilters, filterNames, err := selectFilters(filters, *filterTypes)
	if err != nil {
		exitWithError(errorLog, errorLogFile, err)
	}

	var action types.Action
	for t, a := range actions {
		if t.String() == *actionType {
			action = a
			break
		}
	}
	if action == nil {
		exitWithError(errorLog, errorLogFile, errors.New("Action is not found."))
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
		exitWithError(errorLog, errorLogFile, errors.New("Cloud provider not found."))
	}

	items, err := operations[*op].Execute(clouds)
	if err != nil {
		exitWithError(errorLog, errorLogFile, fmt.Errorf("Operation %s failed: %w", op.String(), err))
	}
	for _, filter := range matchedFilters {
		items, err = filter.Execute(items)
		if err != nil {
			exitWithError(errorLog, errorLogFile, fmt.Errorf("Filter failed: %w", err))
		}
	}
	if err := action.Execute(*op, filterNames, items); err != nil {
		exitWithError(errorLog, errorLogFile, fmt.Errorf("Action %s failed: %w", *actionType, err))
	}
	if err := finishErrorLog(errorLog, errorLogFile, *errorLogPath); err != nil {
		// The file is closed and possibly incomplete, so the error can only go to the console.
		exitWithError(nil, nil, err)
	}
}

// openErrorLog creates (or truncates) the error log at path, creating its parent directories. Truncating makes sure a
// run never leaves the problems of an earlier run behind. An empty path is an error.
func openErrorLog(path string) (*os.File, error) {
	if path == "" {
		return nil, errors.New("the error log path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("failed to create the directory of the error log %s: %w", path, err)
	}
	file, err := os.Create(path)
	if err != nil {
		return nil, fmt.Errorf("failed to create the error log %s: %w", path, err)
	}
	return file, nil
}

// exitWithError reports the unrecoverable err and exits 1. It is used instead of log.Fatalf, which would skip the
// deferred functions. errorLog and file may be nil when the error log is not open (yet).
func exitWithError(errorLog *types.ErrorLog, file *os.File, err error) {
	reportFatalError(errorLog, file, err)
	os.Exit(1)
}

// reportFatalError is the testable part of exitWithError: it logs err, records it as a "MAIN" problem when the error
// log exists and closes the file when it is open.
func reportFatalError(errorLog *types.ErrorLog, file *os.File, err error) {
	log.Errorf("[MAIN] %s", err.Error())
	if errorLog != nil {
		errorLog.Add("MAIN", "", err)
	}
	if file != nil {
		if closeErr := file.Close(); closeErr != nil {
			log.Errorf("[MAIN] Failed to close the error log: %s", closeErr.Error())
		}
	}
}

// finishErrorLog closes the error log file after a successful action and prints the recorded problems with a summary
// to the console. It returns an error when the file could not be written or closed, because the error log is
// incomplete then; the problems are already on the console at that point.
func finishErrorLog(errorLog *types.ErrorLog, file *os.File, path string) error {
	closeErr := file.Close()

	problems := errorLog.Problems()
	for _, p := range problems {
		log.Warn(types.FormatProblem(p))
	}
	if len(problems) > 0 {
		log.Warnf("[MAIN] Action completed with %d problem(s), see %s", len(problems), path)
	} else {
		log.Info("Action completed.")
	}

	if err := errorLog.Err(); err != nil {
		return fmt.Errorf("failed to write the error log %s: %w", path, err)
	}
	if closeErr != nil {
		return fmt.Errorf("failed to close the error log %s: %w", path, closeErr)
	}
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
	println("ERROR LOG:\n\t-error-log-path=/location/of/error.log (default: error.log)")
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
