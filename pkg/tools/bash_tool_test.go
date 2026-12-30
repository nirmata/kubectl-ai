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

func TestValidateShellCommandPaths(t *testing.T) {
	t.Setenv("HOME", testHome)
	t.Setenv("SKILL_DIR", "") // nctl does not set it; the skills still write ${SKILL_DIR}/scripts/...

	allowed := []string{
		"bash " + testSkillDir + "/scripts/preflight.sh",
		"bash " + testSkillDir + "/scripts/preflight.sh 2>&1",
		"bash ~/.nirmata/nctl/skills/compliance/cis-benchmark-scan/scripts/preflight.sh",
		"cd " + testSkillDir + " && bash scripts/preflight.sh",
		"echo done > out.md",
		"kubectl get pods -A | head -5",
		// A skill directory the command sets itself before using it (#2131 in nirmata/control-hub).
		"SKILL_DIR=" + testSkillDir + " && bash ${SKILL_DIR}/scripts/preflight.sh",
		"SKILL_DIR=" + testSkillDir + "; bash $SKILL_DIR/scripts/scan.sh kubernetes all",
		"export SKILL_DIR=" + testSkillDir + "; bash ${SKILL_DIR}/scripts/preflight.sh",
		"SKILL_DIR=\"" + testSkillDir + "\" && bash \"${SKILL_DIR}/scripts/preflight.sh\"",
		"SKILL_DIR='" + testSkillDir + "'\nbash ${SKILL_DIR}/scripts/preflight.sh",
		"SKILL_DIR=~/.nirmata/nctl/skills/compliance/cis-benchmark-scan && bash ${SKILL_DIR}/scripts/preflight.sh",
		"S=" + testSkillDir + " && R=out && bash $S/scripts/generate-report.sh kubernetes > $R/report.md",
		// Redirects to the null device or the command's own streams.
		"bash " + testSkillDir + "/scripts/preflight.sh 2>/dev/null",
		"kubectl get ns > /dev/null 2>&1",
		"echo warn >/dev/stderr",
	}
	for _, c := range allowed {
		if err := validateShellCommandPaths(c, testWorkDir, testAllowedDirs); err != nil {
			t.Errorf("%q: want allowed, got %v", c, err)
		}
	}

	denied := []string{
		"echo hi > /etc/x",
		"cat /etc/os-release",
		"bash ${SKILL_DIR}/scripts/preflight.sh", // unset: the shell runs /scripts/preflight.sh
		"echo x > /dev/sda",
		// The variable points outside the allowed directories.
		"X=/etc && cat $X/passwd",
		"X=/agent && cat $X/../etc/passwd",
		// A space-separated prefix applies after the shell has expanded $X.
		"X=/agent cat $X/etc/passwd",
		// The assignment may not run before the use, so the environment's value is checked.
		"false && X=/agent; cat $X/etc/passwd",
		// The rest of the command can rebind the variable.
		"X=/agent; X=/; cat $X/etc/passwd",
		"X=/agent; (X=/); cat $X/etc/passwd",
		"X=/agent; unset X; cat $X/etc/passwd",
		"X=/agent; read X < in.txt; cat $X/etc/passwd",
		"X=/agent; for X in /; do cat $X/etc/passwd; done",
		"X=/agent; eval 'X=/'; cat $X/etc/passwd",
		"X=/agent; . ./env.sh; cat $X/etc/passwd",
		"X=/agent; source ./env.sh; cat $X/etc/passwd",
		"X=/agent; declare X=/; cat $X/etc/passwd",
		"X=/agent; X+=/../..; cat $X/etc/passwd",
		"X=/agent; X[0]=/; cat $X/etc/passwd",
		"X=/agent; X[1]+=x; X=/; cat $X/etc/passwd",
		// IFS changes how bash splits $X: `cat /agen /etc/passwd`.
		"IFS=t; X=/agent; cat $X/etc/passwd",
		"X=/agent; IFS=t cat $X/etc/passwd",
		// bash splits the value into two paths; the second is /etc/passwd.
		"X=\"/agent/a /agent/b/../../etc/passwd\"; cat $X",
		// Tilde forms other than ~ and ~/ are not expanded by the check.
		"X=~root && cat $X/.ssh/id_rsa",
		"X=~+ && cat $X/../etc/passwd",
		// A value that is not literal is not used.
		"X=$(echo /agent) && cat $X/etc/passwd",
		"X=\"$HOME/..\" && cat $X/etc/passwd",
	}
	for _, c := range denied {
		err := validateShellCommandPaths(c, testWorkDir, testAllowedDirs)
		if err == nil || !strings.Contains(err.Error(), "outside allowed directories") {
			t.Errorf("%q: want denied, got %v", c, err)
		}
	}
}
