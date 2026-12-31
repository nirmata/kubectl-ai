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
	"strings"
	"testing"
)

// The layout of an nctl agent Job: the working directory, the exported skills and nctl's home.
const (
	testHome     = "/home/nctl"
	testWorkDir  = "/agent"
	testSkillDir = "/home/nctl/.nirmata/nctl/skills/compliance/cis-benchmark-scan"
)

var testAllowedDirs = []string{testWorkDir, "/home/nctl/.nirmata/nctl/skills", "/home/nctl/.nirmata/nctl"}

func checkPaths(t *testing.T, allowed, denied []string) {
	t.Helper()
	for _, c := range allowed {
		if err := validateShellCommandPaths(c, testWorkDir, testAllowedDirs); err != nil {
			t.Errorf("%q: want allowed, got %v", c, err)
		}
	}
	for _, c := range denied {
		err := validateShellCommandPaths(c, testWorkDir, testAllowedDirs)
		if err == nil || !strings.Contains(err.Error(), "outside allowed directories") {
			t.Errorf("%q: want denied, got %v", c, err)
		}
	}
}

// The Job exports SKILL_DIR (nirmata/control-hub#2131), so the skills' commands resolve.
func TestValidateShellCommandPaths(t *testing.T) {
	t.Setenv("HOME", testHome)
	t.Setenv("SKILL_DIR", testSkillDir)

	allowed := []string{
		"bash " + testSkillDir + "/scripts/preflight.sh",
		"bash " + testSkillDir + "/scripts/preflight.sh 2>&1",
		"bash ~/.nirmata/nctl/skills/compliance/cis-benchmark-scan/scripts/preflight.sh",
		"cd " + testSkillDir + " && bash scripts/preflight.sh",
		"echo done > out.md",
		"kubectl get pods -A | head -5",
		"bash ${SKILL_DIR}/scripts/preflight.sh",
		// The model sets the variable again to the same directory.
		"SKILL_DIR=" + testSkillDir + " && bash ${SKILL_DIR}/scripts/preflight.sh",
		"SKILL_DIR=" + testSkillDir + "; bash $SKILL_DIR/scripts/scan.sh kubernetes all",
		"export SKILL_DIR=" + testSkillDir + "; bash ${SKILL_DIR}/scripts/preflight.sh",
		"SKILL_DIR=\"" + testSkillDir + "\" && bash \"${SKILL_DIR}/scripts/preflight.sh\"",
		"SKILL_DIR='" + testSkillDir + "'\nbash ${SKILL_DIR}/scripts/preflight.sh",
		"SKILL_DIR=~/.nirmata/nctl/skills/compliance/cis-benchmark-scan && bash ${SKILL_DIR}/scripts/preflight.sh",
		// Redirects to the null device or the command's own streams.
		"bash ${SKILL_DIR}/scripts/preflight.sh 2>/dev/null",
		"kubectl get ns > /dev/null 2>&1",
		"echo warn >/dev/stderr",
	}
	denied := []string{
		"echo hi > /etc/x",
		"cat /etc/os-release",
		"echo x > /dev/sda",
		"echo x > /dev/null/../../etc/passwd",
		// Only a literal device path is accepted, not one that expands to it.
		"echo x > ${SKILL_DIR}/../../../../../../dev/null",
		// The command points the variable outside the allowed directories: refused although the
		// environment's value is inside them.
		"SKILL_DIR=/etc && cat $SKILL_DIR/passwd",
		"SKILL_DIR=/etc; cat ${SKILL_DIR}/passwd",
		"export SKILL_DIR='/etc' && cat $SKILL_DIR/passwd",
		"SKILL_DIR=" + testSkillDir + "/../../../../../.. && cat $SKILL_DIR/etc/passwd",
	}
	checkPaths(t, allowed, denied)
}

// Without SKILL_DIR in the environment a path that uses it is checked as the environment gives
// it, whatever the command assigns: bash does not always use the command's value.
func TestValidateShellCommandPaths_unsetVariable(t *testing.T) {
	t.Setenv("HOME", testHome)
	t.Setenv("SKILL_DIR", "")
	t.Setenv("X", "")

	allowed := []string{
		"bash " + testSkillDir + "/scripts/preflight.sh 2>/dev/null",
	}
	denied := []string{
		"bash ${SKILL_DIR}/scripts/preflight.sh", // the shell runs /scripts/preflight.sh
		"SKILL_DIR=" + testSkillDir + " && bash ${SKILL_DIR}/scripts/preflight.sh",
		"X=/etc && cat $X/passwd",
		"X=/agent && cat $X/../etc/passwd",
		"X=/agent cat $X/etc/passwd",
		"false && X=/agent; cat $X/etc/passwd",
		// A child shell does not inherit an unexported variable: it reads /etc/passwd.
		"X=/agent; bash -c 'cat $X/etc/passwd' > $X/out",
		// bash rebinds the variable itself.
		"X=/agent/a/b/c; (( X = 1 )); cat $X/../../../etc/passwd",
		"X=/agent/a/b/c; exec {X}>/dev/null; cat $X/../../../etc/passwd",
		"_=/agent; cat $_/etc/passwd",
		"X=/agent; unset X; cat $X/etc/passwd",
		"X=/agent; X=/; cat $X/etc/passwd",
		"IFS=t; X=/agent; cat $X/etc/passwd",
		"X=~root && cat $X/.ssh/id_rsa",
		"X=$(echo /agent) && cat $X/etc/passwd",
	}
	checkPaths(t, allowed, denied)
}
