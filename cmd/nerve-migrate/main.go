package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"neuralmail/internal/config"
	"neuralmail/internal/startup"
	"neuralmail/internal/store"
)

const usageText = `Usage:
  nerve-migrate up     [--scope core|cloud|all] [--to <version>] [--protected] [--core-target <version>]
  nerve-migrate down   --scope core --steps 1
  nerve-migrate status [--scope core|cloud|all]
  nerve-migrate provision-runtime-role [--role <name>] [--password-env <var> | --password-file <path>]
`

type action string

const (
	actionUp                   action = "up"
	actionDown                 action = "down"
	actionStatus               action = "status"
	actionProvisionRuntimeRole action = "provision-runtime-role"
)

const (
	defaultRuntimeRoleName        = "nerve_runtime"
	defaultRuntimeRolePasswordEnv = "NERVE_RUNTIME_DB_PASSWORD"
)

type migrationScope string

const (
	scopeCore  migrationScope = "core"
	scopeCloud migrationScope = "cloud"
	scopeAll   migrationScope = "all"
)

type command struct {
	action       action
	scope        migrationScope
	target       *int64
	coreTarget   *int64
	protected    bool
	roleName     string
	passwordEnv  string
	passwordFile string
	help         bool
}

type migrationStatus struct {
	Current int64
	Head    int64
	Pending []int64
}

type migrationBackend interface {
	Status(context.Context, migrationScope) (migrationStatus, error)
	Up(context.Context, migrationScope, *int64) error
	Down(context.Context, migrationScope) error
	ProvisionRuntimeRole(context.Context, string, string) error
	Close() error
}

type openBackendFunc func() (migrationBackend, error)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	if err := run(ctx, os.Args[1:], os.Stdout, openStoreBackend); err != nil {
		fmt.Fprintf(os.Stderr, "nerve-migrate: %v\n", err)
		os.Exit(1)
	}
}

// run parses the complete command before invoking openBackend. Keeping parsing
// on this side of the dependency boundary makes help and invalid input safe to
// use without configuration or database access.
func run(ctx context.Context, args []string, stdout io.Writer, openBackend openBackendFunc) error {
	cmd, err := parseCommand(args)
	if err != nil {
		return err
	}
	if cmd.help {
		_, err := io.WriteString(stdout, usageText)
		return err
	}

	if err := validateCompiledCommand(cmd); err != nil {
		return err
	}

	var rolePassword string
	if cmd.action == actionProvisionRuntimeRole {
		rolePassword, err = resolveRuntimeRolePassword(cmd)
		if err != nil {
			return err
		}
	}

	backend, err := openBackend()
	if err != nil {
		if backend != nil {
			if closeErr := backend.Close(); closeErr != nil {
				return errors.Join(err, fmt.Errorf("close migration backend: %w", closeErr))
			}
		}
		return err
	}
	if backend == nil {
		return errors.New("open migration backend: returned nil backend")
	}

	output, commandErr := executeWithPassword(ctx, cmd, backend, rolePassword)
	closeErr := backend.Close()
	if commandErr != nil {
		if closeErr != nil {
			return errors.Join(commandErr, fmt.Errorf("close migration backend: %w", closeErr))
		}
		return commandErr
	}
	if closeErr != nil {
		return fmt.Errorf("close migration backend: %w", closeErr)
	}

	if _, err := io.WriteString(stdout, output); err != nil {
		return fmt.Errorf("write migration status: %w", err)
	}
	return nil
}

func parseCommand(args []string) (command, error) {
	if len(args) == 1 && isHelp(args[0]) {
		return command{help: true}, nil
	}
	if len(args) == 2 && isAction(args[0]) && isHelp(args[1]) {
		return command{help: true}, nil
	}
	if len(args) == 0 {
		return command{}, errors.New("missing command (expected up, down, status, or provision-runtime-role)")
	}

	cmd := command{action: action(args[0]), scope: scopeAll}
	if !isAction(args[0]) {
		return command{}, fmt.Errorf("unknown command %q (expected up, down, status, or provision-runtime-role)", args[0])
	}

	var (
		scopeValue      string
		targetText      string
		coreTargetText  string
		stepsText       string
		roleValue       string
		passwordEnvVal  string
		passwordFileVal string
		scopeSet        bool
		targetSet       bool
		coreTargetSet   bool
		protectedSet    bool
		stepsSet        bool
		roleSet         bool
		passwordEnvSet  bool
		passwordFileSet bool
	)
	for i := 1; i < len(args); i++ {
		if args[i] == "--protected" {
			if protectedSet {
				return command{}, errors.New("--protected may be specified only once")
			}
			protectedSet = true
			cmd.protected = true
			continue
		}
		name, value, hasValue, err := splitFlag(args, &i)
		if err != nil {
			return command{}, err
		}
		switch name {
		case "scope":
			if scopeSet {
				return command{}, errors.New("--scope may be specified only once")
			}
			scopeSet = true
			scopeValue = value
		case "to":
			if targetSet {
				return command{}, errors.New("--to may be specified only once")
			}
			targetSet = true
			targetText = value
		case "core-target":
			if coreTargetSet {
				return command{}, errors.New("--core-target may be specified only once")
			}
			coreTargetSet = true
			coreTargetText = value
		case "steps":
			if stepsSet {
				return command{}, errors.New("--steps may be specified only once")
			}
			stepsSet = true
			stepsText = value
		case "role":
			if roleSet {
				return command{}, errors.New("--role may be specified only once")
			}
			roleSet = true
			roleValue = value
		case "password-env":
			if passwordEnvSet {
				return command{}, errors.New("--password-env may be specified only once")
			}
			passwordEnvSet = true
			passwordEnvVal = value
		case "password-file":
			if passwordFileSet {
				return command{}, errors.New("--password-file may be specified only once")
			}
			passwordFileSet = true
			passwordFileVal = value
		case "protected":
			return command{}, errors.New("--protected does not take a value")
		default:
			return command{}, fmt.Errorf("unknown flag --%s", name)
		}
		if !hasValue {
			return command{}, fmt.Errorf("--%s requires a value", name)
		}
	}

	if scopeSet {
		scope, err := parseScope(scopeValue)
		if err != nil {
			return command{}, err
		}
		cmd.scope = scope
	}

	switch cmd.action {
	case actionUp:
		if stepsSet {
			return command{}, errors.New("--steps is valid only with down")
		}
		if roleSet || passwordEnvSet || passwordFileSet {
			return command{}, errors.New("--role, --password-env, and --password-file are valid only with provision-runtime-role")
		}
		if targetSet && coreTargetSet {
			return command{}, errors.New("--to and --core-target cannot be combined")
		}
		if coreTargetSet && cmd.scope == scopeCloud {
			return command{}, errors.New("--core-target cannot be used with --scope cloud")
		}
		if targetSet {
			target, err := parseDecimal("migration target", targetText)
			if err != nil {
				return command{}, err
			}
			cmd.target = &target
		}
		if coreTargetSet {
			target, err := parseDecimal("core migration target", coreTargetText)
			if err != nil {
				return command{}, err
			}
			cmd.coreTarget = &target
		}
	case actionStatus:
		if targetSet || coreTargetSet || protectedSet {
			return command{}, errors.New("--to, --core-target, and --protected are valid only with up")
		}
		if stepsSet {
			return command{}, errors.New("--steps is valid only with down")
		}
		if roleSet || passwordEnvSet || passwordFileSet {
			return command{}, errors.New("--role, --password-env, and --password-file are valid only with provision-runtime-role")
		}
	case actionDown:
		if targetSet || coreTargetSet || protectedSet {
			return command{}, errors.New("--to, --core-target, and --protected are valid only with up")
		}
		if roleSet || passwordEnvSet || passwordFileSet {
			return command{}, errors.New("--role, --password-env, and --password-file are valid only with provision-runtime-role")
		}
		if !scopeSet || cmd.scope != scopeCore {
			return command{}, errors.New("down requires explicit --scope core")
		}
		if !stepsSet {
			return command{}, errors.New("down requires --steps 1")
		}
		steps, err := parseDecimal("rollback steps", stepsText)
		if err != nil {
			return command{}, err
		}
		if steps != 1 {
			return command{}, errors.New("down supports exactly one step (--steps 1)")
		}
	case actionProvisionRuntimeRole:
		if scopeSet || targetSet || coreTargetSet || protectedSet || stepsSet {
			return command{}, errors.New("provision-runtime-role only accepts --role, --password-env, and --password-file")
		}
		if passwordEnvSet && passwordFileSet {
			return command{}, errors.New("--password-env and --password-file cannot be combined")
		}
		if !roleSet {
			roleValue = defaultRuntimeRoleName
		}
		if err := startup.ValidateRuntimeRoleName(roleValue); err != nil {
			return command{}, err
		}
		cmd.roleName = roleValue
		if passwordFileSet {
			cmd.passwordFile = passwordFileVal
		} else if passwordEnvSet {
			cmd.passwordEnv = passwordEnvVal
		} else {
			cmd.passwordEnv = defaultRuntimeRolePasswordEnv
		}
	}

	return cmd, nil
}

func splitFlag(args []string, index *int) (name, value string, hasValue bool, err error) {
	arg := args[*index]
	if !strings.HasPrefix(arg, "--") || arg == "--" {
		return "", "", false, fmt.Errorf("unexpected argument %q", arg)
	}
	flagText := strings.TrimPrefix(arg, "--")
	if flagText == "" {
		return "", "", false, fmt.Errorf("unexpected argument %q", arg)
	}
	if name, value, found := strings.Cut(flagText, "="); found {
		if name == "" {
			return "", "", false, fmt.Errorf("unexpected argument %q", arg)
		}
		return name, value, value != "", nil
	}

	name = flagText
	if *index+1 >= len(args) || strings.HasPrefix(args[*index+1], "--") {
		return name, "", false, nil
	}
	*index++
	return name, args[*index], true, nil
}

func parseScope(value string) (migrationScope, error) {
	switch migrationScope(value) {
	case scopeCore, scopeCloud, scopeAll:
		return migrationScope(value), nil
	default:
		return "", fmt.Errorf("invalid scope %q (expected core, cloud, or all)", value)
	}
}

func parseDecimal(label, value string) (int64, error) {
	if value == "" {
		return 0, fmt.Errorf("%s must be non-empty ASCII decimal digits", label)
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return 0, fmt.Errorf("%s %q must contain only ASCII decimal digits", label, value)
		}
	}
	parsed, err := strconv.ParseUint(value, 10, 63)
	if err != nil {
		return 0, fmt.Errorf("%s %q is out of range", label, value)
	}
	return int64(parsed), nil
}

func isAction(value string) bool {
	switch action(value) {
	case actionUp, actionDown, actionStatus, actionProvisionRuntimeRole:
		return true
	default:
		return false
	}
}

func isHelp(value string) bool {
	return value == "--help" || value == "-h"
}

func resolveRuntimeRolePassword(cmd command) (string, error) {
	if cmd.passwordFile != "" {
		raw, err := os.ReadFile(cmd.passwordFile)
		if err != nil {
			return "", fmt.Errorf("read runtime role password file: %w", err)
		}
		pw := strings.TrimRight(string(raw), "\r\n")
		if pw == "" {
			return "", errors.New("runtime role password file is empty")
		}
		return pw, nil
	}
	pw := os.Getenv(cmd.passwordEnv)
	if pw == "" {
		return "", fmt.Errorf("runtime role password environment variable %s is empty", cmd.passwordEnv)
	}
	return pw, nil
}

func execute(ctx context.Context, cmd command, backend migrationBackend) (string, error) {
	var pw string
	if cmd.action == actionProvisionRuntimeRole {
		var err error
		pw, err = resolveRuntimeRolePassword(cmd)
		if err != nil {
			return "", err
		}
	}
	return executeWithPassword(ctx, cmd, backend, pw)
}

func executeWithPassword(ctx context.Context, cmd command, backend migrationBackend, rolePassword string) (string, error) {
	if err := validateCompiledCommand(cmd); err != nil {
		return "", err
	}
	switch cmd.action {
	case actionStatus:
		statuses, err := readStatuses(ctx, backend, cmd.scope)
		if err != nil {
			return "", err
		}
		return formatStatuses(statuses), nil
	case actionUp:
		initial, err := readStatuses(ctx, backend, cmd.scope)
		if err != nil {
			return "", err
		}
		targets := make([]int64, len(initial))
		for i, scoped := range initial {
			maxTarget := maxTargetForCommand(cmd, scoped.scope)
			target := targetForCommand(cmd, scoped.scope, maxTarget)
			if target > maxTarget {
				return "", fmt.Errorf(
					"%s migration target %d exceeds compiled runtime maximum %d",
					scoped.scope,
					target,
					maxTarget,
				)
			}
			if err := validateTarget(scoped.scope, scoped.status, target); err != nil {
				return "", err
			}
			targets[i] = target
		}

		for i, scoped := range initial {
			target := targets[i]
			if scoped.status.Current == target {
				continue
			}
			if err := backend.Up(ctx, scoped.scope, &target); err != nil {
				return "", fmt.Errorf("migrate %s to %d: %w", scoped.scope, target, err)
			}
		}

		statuses, err := readStatuses(ctx, backend, cmd.scope)
		if err != nil {
			return "", err
		}
		return formatStatuses(statuses), nil
	case actionDown:
		initial, err := readStatuses(ctx, backend, scopeCore)
		if err != nil {
			return "", err
		}
		if initial[0].status.Current == 0 {
			return "", errors.New("core has no applied migration to roll back")
		}
		if err := backend.Down(ctx, scopeCore); err != nil {
			return "", fmt.Errorf("roll back core migration: %w", err)
		}
		statuses, err := readStatuses(ctx, backend, scopeCore)
		if err != nil {
			return "", err
		}
		return formatStatuses(statuses), nil
	case actionProvisionRuntimeRole:
		if err := backend.ProvisionRuntimeRole(ctx, cmd.roleName, rolePassword); err != nil {
			return "", err
		}
		return fmt.Sprintf("role=%s status=provisioned\n", cmd.roleName), nil
	default:
		return "", fmt.Errorf("unsupported command %q", cmd.action)
	}
}

func maxTargetForCommand(cmd command, scope migrationScope) int64 {
	if scope == scopeCore && startup.CompiledSchemaWindow == "" && (cmd.protected || cmd.coreTarget != nil) {
		return startup.ProtectedOSSCoreVersion
	}
	return defaultTarget(scope)
}

func targetForCommand(cmd command, scope migrationScope, maxTarget int64) int64 {
	if scope == scopeCore && cmd.coreTarget != nil {
		return *cmd.coreTarget
	}
	if cmd.target != nil {
		return *cmd.target
	}
	return maxTarget
}

func defaultTarget(scope migrationScope) int64 {
	switch scope {
	case scopeCore:
		window, err := startup.EffectiveMigrationWindow()
		if err != nil {
			return -1
		} // execute validates before reading the backend.
		return window.CoreMaxSupported
	case scopeCloud:
		return startup.RuntimeCloudMaxSupported
	default:
		return -1
	}
}

type scopedStatus struct {
	scope  migrationScope
	status migrationStatus
}

func readStatuses(ctx context.Context, backend migrationBackend, scope migrationScope) ([]scopedStatus, error) {
	scopes, err := expandScopes(scope)
	if err != nil {
		return nil, err
	}
	statuses := make([]scopedStatus, 0, len(scopes))
	for _, selected := range scopes {
		status, err := backend.Status(ctx, selected)
		if err != nil {
			return nil, fmt.Errorf("read %s migration status: %w", selected, err)
		}
		statuses = append(statuses, scopedStatus{scope: selected, status: status})
	}
	return statuses, nil
}

func expandScopes(scope migrationScope) ([]migrationScope, error) {
	switch scope {
	case scopeCore:
		return []migrationScope{scopeCore}, nil
	case scopeCloud:
		return []migrationScope{scopeCloud}, nil
	case scopeAll:
		return []migrationScope{scopeCore, scopeCloud}, nil
	default:
		return nil, fmt.Errorf("unsupported migration scope %q", scope)
	}
}

func validateTarget(scope migrationScope, status migrationStatus, target int64) error {
	if status.Current == target {
		return nil
	}
	for _, pending := range status.Pending {
		if pending == target {
			return nil
		}
	}
	return fmt.Errorf(
		"%s migration target %d is neither current (%d) nor pending (%s)",
		scope,
		target,
		status.Current,
		formatVersions(status.Pending),
	)
}

func formatStatuses(statuses []scopedStatus) string {
	var output strings.Builder
	for _, scoped := range statuses {
		pending := append([]int64(nil), scoped.status.Pending...)
		sort.Slice(pending, func(i, j int) bool { return pending[i] < pending[j] })
		fmt.Fprintf(
			&output,
			"%s current=%04d head=%04d pending=%d pending_versions=%s\n",
			scoped.scope,
			scoped.status.Current,
			scoped.status.Head,
			len(pending),
			formatVersions(pending),
		)
	}
	return output.String()
}

func formatVersions(versions []int64) string {
	if len(versions) == 0 {
		return "[]"
	}
	formatted := make([]string, len(versions))
	for i, version := range versions {
		formatted[i] = fmt.Sprintf("%04d", version)
	}
	return "[" + strings.Join(formatted, ",") + "]"
}

type storeBackend struct {
	store *store.Store
}

func openStoreBackend() (migrationBackend, error) {
	cfg, err := config.Load(config.ConfigPathFromEnv())
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	storeInstance, err := store.Open(cfg.Database.DSN)
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	return &storeBackend{store: storeInstance}, nil
}

func (b *storeBackend) Status(ctx context.Context, scope migrationScope) (migrationStatus, error) {
	var (
		status store.MigrationStatus
		err    error
	)
	switch scope {
	case scopeCore:
		status, err = store.MigrationStatusCore(ctx, b.store.DB())
	case scopeCloud:
		status, err = store.MigrationStatusCloud(ctx, b.store.DB())
	default:
		return migrationStatus{}, fmt.Errorf("unsupported migration scope %q", scope)
	}
	if err != nil {
		return migrationStatus{}, err
	}
	return migrationStatus{
		Current: status.Current,
		Head:    status.Head,
		Pending: append([]int64(nil), status.Pending...),
	}, nil
}

func (b *storeBackend) Up(ctx context.Context, scope migrationScope, target *int64) error {
	switch scope {
	case scopeCore:
		if target != nil {
			return store.MigrateUpToCore(ctx, b.store.DB(), *target)
		}
		return errors.New("core migration target is required")
	case scopeCloud:
		if target != nil {
			return store.MigrateUpToCloud(ctx, b.store.DB(), *target)
		}
		return errors.New("cloud migration target is required")
	default:
		return fmt.Errorf("unsupported migration scope %q", scope)
	}
}

func (b *storeBackend) Down(ctx context.Context, scope migrationScope) error {
	if scope != scopeCore {
		return fmt.Errorf("unsupported rollback scope %q", scope)
	}
	return store.MigrateDownCore(ctx, b.store.DB())
}

func (b *storeBackend) ProvisionRuntimeRole(ctx context.Context, roleName, password string) error {
	return startup.ProvisionRuntimeRole(ctx, b.store.DB(), roleName, password)
}

func (b *storeBackend) Close() error {
	return b.store.Close()
}

func validateCompiledCommand(cmd command) error {
	window, err := startup.EffectiveMigrationWindow()
	if err != nil {
		return err
	}
	if startup.CompiledSchemaWindow == "" {
		return nil
	}
	if cmd.action == actionDown {
		return errors.New("successor Core down is forbidden")
	}
	if cmd.action == actionProvisionRuntimeRole {
		return errors.New("successor provision-runtime-role is forbidden")
	}
	if cmd.protected || cmd.coreTarget != nil {
		return errors.New("successor migrator uses compiled schema window")
	}
	if cmd.scope != scopeCore {
		return errors.New("successor migrator requires explicit --scope core")
	}
	if cmd.target != nil && (*cmd.target < window.CoreMinRequired || *cmd.target > window.CoreMaxSupported) {
		return errors.New("successor migration target is outside the compiled window")
	}
	return nil
}
