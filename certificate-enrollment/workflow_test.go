package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestPublishWorkflowUsesEphemeralCredentials(t *testing.T) {
	data, err := os.ReadFile("../.github/workflows/certificate-enrollment-image.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				Name string `json:"name"`
				Run  string `json:"run"`
			} `json:"steps"`
		} `json:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	var script string
	for _, step := range workflow.Jobs["build"].Steps {
		if step.Name == "Publish image" {
			script = strings.ReplaceAll(step.Run, "${{ github.sha }}", "test-sha")
		}
	}
	if script == "" {
		t.Fatal("publish step not found")
	}
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "failure"}[fail], func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			if err := os.Mkdir(bin, 0700); err != nil {
				t.Fatal(err)
			}
			docker := `#!/bin/sh
set -eu
[ "$1" = push ]
! grep -F "$GHCR_TOKEN" "$DOCKER_CONFIG/config.json"
! grep -F "$GHCR_TOKEN" "$(command -v docker-credential-enrollment-env)"
printf 'ghcr.io\n' | docker-credential-enrollment-env get | node -e '
let input = "";
process.stdin.on("data", chunk => input += chunk);
process.stdin.on("end", () => {
  const credentials = JSON.parse(input);
  if (credentials.Username !== process.env.GHCR_USERNAME || credentials.Secret !== process.env.GHCR_TOKEN) process.exit(1);
});'
printf '%s\n' "$2" >> "$MOCK_LOG"
[ "$MOCK_FAIL" != true ]
`
			if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(docker), 0700); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("sh", "-c", script)
			cmd.Env = append(os.Environ(),
				"RUNNER_TEMP="+dir,
				"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"GHCR_USERNAME=test-user", "GHCR_TOKEN=test-token",
				"MOCK_LOG="+filepath.Join(dir, "pushes"),
				"MOCK_FAIL="+map[bool]string{false: "false", true: "true"}[fail])
			output, err := cmd.CombinedOutput()
			if (err != nil) != fail {
				t.Fatalf("publish step error %v: %s", err, output)
			}
			for _, name := range []string{
				"certificate-enrollment-docker/config.json",
				"certificate-enrollment-bin/docker-credential-enrollment-env",
			} {
				if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
					t.Fatalf("temporary file %s was not removed: %v", name, err)
				}
			}
			pushes, err := os.ReadFile(filepath.Join(dir, "pushes"))
			if err != nil || !strings.Contains(string(pushes), ":sha-test-sha") ||
				(!fail && !strings.Contains(string(pushes), ":main")) {
				t.Fatalf("unexpected pushes %q: %v", pushes, err)
			}
		})
	}
}
