// Copyright 2025 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/GoogleCloudPlatform/kubectl-ai/gollm"
	"github.com/GoogleCloudPlatform/kubectl-ai/pkg/sandbox"
	"k8s.io/klog/v2"
)

const (
	defaultBashBin = "/bin/bash"
)

// expandShellVar expands shell variables and syntax using bash
func expandShellVar(value string) (string, error) {
	return expandShellVarWith(value, nil)
}

// expandShellVarWith expands value like expandShellVar, taking a variable from local when it is
// there and from the process environment otherwise.
func expandShellVarWith(value string, local map[string]string) (string, error) {
	if strings.Contains(value, "~") {
		if len(value) >= 2 && value[0] == '~' && os.IsPathSeparator(value[1]) {
			value = filepath.Join(homeDir(), value[2:])
		}
	}
	return os.Expand(value, func(name string) string {
		if v, ok := local[name]; ok {
			return v
		}
		return os.Getenv(name)
	}), nil
}

func homeDir() string {
	if runtime.GOOS == "windows" {
		return os.Getenv("USERPROFILE")
	}
	return os.Getenv("HOME")
}

// leadingAssignmentRe matches one plain assignment at the start of a command, `NAME=value` or
// `export NAME=value`, ended by `;`, `&&` or a newline, so that it has run before anything after
// it. The value must be literal: unquoted, single-quoted, or double-quoted without `$`, backticks
// or backslashes. A space-separated prefix (`NAME=value cmd $NAME`) is not matched: the shell
// expands $NAME there before the assignment applies.
var leadingAssignmentRe = regexp.MustCompile(
	`^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)=("[^"$` + "`" + `\\]*"|'[^']*'|[^\s;&|<>()$` + "`" + `"'\\]*)[ \t]*(?:;|&&|\n)`)

// rebindsVarsRe matches builtins and syntax that can set or clear a variable later in a command.
// When the rest of a command uses any of them, its leading assignments are not trusted.
var rebindsVarsRe = regexp.MustCompile(
	`\b(?:eval|source|declare|typeset|local|readonly|unset|read|mapfile|readarray|getopts|for|select|printf|let)\b|(?:^|[;&|(\s])\.\s`)

// leadingAssignments returns the variables a command sets, with literal values, before anything
// else in it runs. A model that follows a skill's `bash ${SKILL_DIR}/scripts/x.sh` often writes
// `SKILL_DIR=/path/to/skill && bash ${SKILL_DIR}/scripts/x.sh`. validateShellCommandPaths checks
// each path with these values as well as with the environment's, so a command that points a
// variable outside the allowed directories is refused even when the environment's value is
// inside them. It never accepts a path on these values alone: bash does not always use them (a
// child shell does not inherit an unexported variable, and bash rebinds some names itself).
//
// A variable that the rest of the command assigns again is left out, and so is one whose value
// bash would split, glob or tilde-expand differently. Every variable is left out when the
// command sets IFS or the rest can rebind variables (rebindsVarsRe).
func leadingAssignments(command string) map[string]string {
	local := map[string]string{}
	rest := command
	for {
		m := leadingAssignmentRe.FindStringSubmatchIndex(rest)
		if m == nil {
			break
		}
		name, value := rest[m[2]:m[3]], rest[m[4]:m[5]]
		rest = rest[m[1]:]
		if name == "IFS" {
			// The command changes how bash splits every unquoted expansion after it.
			return nil
		}
		switch {
		case strings.HasPrefix(value, `"`) || strings.HasPrefix(value, "'"):
			value = value[1 : len(value)-1]
		case value == "~":
			value = homeDir()
		case strings.HasPrefix(value, "~/"):
			value = filepath.Join(homeDir(), value[2:])
		}
		// Leave out a value that bash would turn into something else when $NAME is used
		// unquoted: one it splits into words or expands as a glob, or one starting with
		// another tilde form (~user, ~+, ~-) that this check does not expand.
		if strings.ContainsAny(value, " \t\n*?[") || strings.HasPrefix(value, "~") {
			delete(local, name)
			continue
		}
		local[name] = value
	}
	if len(local) == 0 {
		return nil
	}
	if rebindsVarsRe.MatchString(rest) || strings.Contains(rest, "IFS") {
		return nil
	}
	for name := range local {
		// NAME=, NAME+=, NAME[i]= and NAME[i]+= all set the variable again.
		if regexp.MustCompile(`(?:^|[^A-Za-z0-9_])` + name + `(?:\[[^\]]*\])?\+?=`).MatchString(rest) {
			delete(local, name)
		}
	}
	return local
}

// deviceTargets are files a command may redirect to or read from whatever the allowed
// directories are: they hold no data (`2>/dev/null`) or are the command's own streams. Only a
// path written literally as one of them is accepted, not one that expands to it.
var deviceTargets = map[string]bool{
	"/dev/null":   true,
	"/dev/stdout": true,
	"/dev/stderr": true,
	"/dev/stdin":  true,
}

// validateShellCommandPaths validates that all file paths in a shell command are within allowed directories.
// It extracts file paths from redirection operators (>, >>, 2>, 2>>, >|, <, <<) and pipe targets.
func validateShellCommandPaths(command, workDir string, allowedDirs []string) error {
	if len(allowedDirs) == 0 {
		return nil
	}

	// Normalize allowed directories to absolute paths
	normalizedAllowedDirs := make([]string, 0, len(allowedDirs))
	for _, dir := range allowedDirs {
		absDir, err := filepath.Abs(dir)
		if err != nil {
			continue
		}
		normalizedAllowedDirs = append(normalizedAllowedDirs, absDir)
	}

	// Extract file paths from redirection operators and pipes
	filePathPatterns := []*regexp.Regexp{
		// Redirection operators: > file, >> file, 2> file, 2>> file, >| file
		regexp.MustCompile(`(?:^|\s)(?:2>>|2>|>>|>|>|)\s*([^\s&\|;]+)`),
		// Input redirection: < file
		regexp.MustCompile(`(?:^|\s)<\s+([^\s&\|;]+)`),
		// Pipe to tee or redirect: | tee file, | > file, | >> file
		regexp.MustCompile(`\|\s*(?:tee\s+)?([^\s&\|;]+)`),
	}

	extractedPaths := make(map[string]bool)
	local := leadingAssignments(command)

	// Extract paths from different patterns
	for _, pattern := range filePathPatterns {
		matches := pattern.FindAllStringSubmatch(command, -1)
		for _, match := range matches {
			if len(match) > 1 && match[1] != "" {
				path := strings.Trim(match[1], `"'`)
				// Skip empty paths and common command arguments
				if path != "" && !strings.HasPrefix(path, "-") && !strings.HasPrefix(path, "--") {
					extractedPaths[path] = true
				}
			}
		}
	}

	// Validate each extracted path
	for rawPath := range extractedPaths {
		if deviceTargets[rawPath] {
			continue
		}
		// The path must be allowed with the environment's values and with the command's own.
		bindings := []map[string]string{nil}
		if len(local) > 0 {
			bindings = append(bindings, local)
		}
		for _, vars := range bindings {
			if err := validateExpandedPath(rawPath, vars, workDir, normalizedAllowedDirs); err != nil {
				return err
			}
		}
	}

	return nil
}

// validateExpandedPath expands rawPath with vars and refuses it when it resolves outside every
// allowed directory.
func validateExpandedPath(rawPath string, vars map[string]string, workDir string, normalizedAllowedDirs []string) error {
	expandedPath, err := expandShellVarWith(rawPath, vars)
	if err != nil {
		return fmt.Errorf("failed to expand path %q: %w", rawPath, err)
	}

	// Resolve to absolute path
	var absPath string
	if filepath.IsAbs(expandedPath) {
		absPath = expandedPath
	} else {
		absPath = filepath.Join(workDir, expandedPath)
	}
	absPath, err = filepath.Abs(absPath)
	if err != nil {
		return fmt.Errorf("failed to resolve absolute path for %q: %w", expandedPath, err)
	}

	// Normalize the path (clean up .. and .)
	absPath = filepath.Clean(absPath)

	// Check if path is within any allowed directory
	allowed := false
	for _, allowedDir := range normalizedAllowedDirs {
		relPath, err := filepath.Rel(allowedDir, absPath)
		if err == nil && !strings.HasPrefix(relPath, "..") {
			allowed = true
			break
		}
	}

	if !allowed {
		return fmt.Errorf("access denied: path %q is outside allowed directories", absPath)
	}

	return nil
}

type BashTool struct {
	executor sandbox.Executor
}

func NewBashTool(executor sandbox.Executor) *BashTool {
	return &BashTool{executor: executor}
}

func (t *BashTool) Name() string {
	return "bash"
}

func (t *BashTool) Description() string {
	return "Executes a bash command. Use this tool only when you need to execute a shell command."
}

func (t *BashTool) FunctionDefinition() *gollm.FunctionDefinition {
	return &gollm.FunctionDefinition{
		Name:        t.Name(),
		Description: t.Description(),
		Parameters: &gollm.Schema{
			Type: gollm.TypeObject,
			Properties: map[string]*gollm.Schema{
				"command": {
					Type:        gollm.TypeString,
					Description: `The bash command to execute.`,
				},
				"modifies_resource": {
					Type: gollm.TypeString,
					Description: `Whether the command modifies a kubernetes resource.
Possible values:
- "yes" if the command modifies a resource
- "no" if the command does not modify a resource
- "unknown" if the command's effect on the resource is unknown
`,
				},
			},
		},
	}
}

func (t *BashTool) Run(ctx context.Context, args map[string]any) (any, error) {
	kubeconfig := ctx.Value(KubeconfigKey).(string)
	workDir := ctx.Value(WorkDirKey).(string)
	command := args["command"].(string)

	if err := validateCommand(command); err != nil {
		return &sandbox.ExecResult{Command: command, Error: err.Error()}, nil
	}

	// Validate file paths in shell commands against allowed directories
	if allowedDirsValue := ctx.Value(AllowedDirsKey); allowedDirsValue != nil {
		if allowedDirs, ok := allowedDirsValue.([]string); ok && len(allowedDirs) > 0 {
			if err := validateShellCommandPaths(command, workDir, allowedDirs); err != nil {
				return &sandbox.ExecResult{
					Command: command,
					Error:   err.Error(),
				}, nil
			}
		}
	}

	// Prepare environment
	env := os.Environ()
	if kubeconfig != "" {
		kubeconfig, err := expandShellVar(kubeconfig)
		if err != nil {
			return nil, err
		}
		env = append(env, "KUBECONFIG="+kubeconfig)
	}

	return ExecuteWithStreamingHandling(ctx, t.executor, command, workDir, env, DetectKubectlStreaming)
}

func validateCommand(command string) error {
	if strings.Contains(command, "kubectl edit") {
		return fmt.Errorf("interactive mode not supported for kubectl, please use non-interactive commands")
	}
	if strings.Contains(command, "kubectl port-forward") {
		return fmt.Errorf("port-forwarding is not allowed because assistant is running in an unattended mode, please try some other alternative")
	}
	return nil
}

func (t *BashTool) IsInteractive(args map[string]any) (bool, error) {
	commandVal, ok := args["command"]
	if !ok || commandVal == nil {
		return false, nil
	}

	command, ok := commandVal.(string)
	if !ok {
		return false, nil
	}

	return IsInteractiveCommand(command)
}

// CheckModifiesResource determines if the command modifies kubernetes resources
// This is used for permission checks before command execution
// Returns "yes", "no", or "unknown"
func (t *BashTool) CheckModifiesResource(args map[string]any) string {
	command, ok := args["command"].(string)
	if !ok {
		return "unknown"
	}

	if strings.Contains(command, "kubectl") {
		return kubectlModifiesResource(command)
	}

	// Detect destructive bash operations
	commandLower := strings.ToLower(command)

	// Check for file/directory deletion commands
	if strings.Contains(commandLower, " rm ") || strings.HasPrefix(strings.TrimSpace(commandLower), "rm ") {
		// Check if it's recursive deletion (more dangerous)
		if strings.Contains(commandLower, " -r") || strings.Contains(commandLower, " -rf") {
			klog.V(2).Infof("bash destructiveness: detected rm with -r flag (recursive deletion)")
			return "yes"
		}
		klog.V(2).Infof("bash destructiveness: detected rm (file deletion)")
		return "yes"
	}
	if strings.Contains(commandLower, "rmdir ") {
		klog.V(2).Infof("bash destructiveness: detected rmdir")
		return "yes"
	}

	return "unknown"
}
