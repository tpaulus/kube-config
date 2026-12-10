package main

import (
	"os"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestImageWorkflowUsesDockerActions(t *testing.T) {
	data, err := os.ReadFile("../.github/workflows/certificate-enrollment-image.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				Name string            `json:"name"`
				Uses string            `json:"uses"`
				If   string            `json:"if"`
				With map[string]string `json:"with"`
			} `json:"steps"`
		} `json:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}

	var login, metadata, build bool
	for _, step := range workflow.Jobs["build"].Steps {
		switch {
		case strings.HasPrefix(step.Uses, "docker/login-action@"):
			login = step.If == "github.event_name != 'pull_request' && github.ref == 'refs/heads/main'" &&
				step.With["registry"] == "${{ env.REGISTRY }}" &&
				step.With["password"] == "${{ secrets.GITHUB_TOKEN }}"
		case strings.HasPrefix(step.Uses, "docker/metadata-action@"):
			metadata = step.With["images"] == "${{ env.REGISTRY }}/${{ env.IMAGE_NAME }}" &&
				strings.Contains(step.With["tags"], "type=raw,value=main")
		case strings.HasPrefix(step.Uses, "docker/build-push-action@"):
			build = step.With["context"] == "./certificate-enrollment" &&
				step.With["push"] == "${{ github.event_name != 'pull_request' && github.ref == 'refs/heads/main' }}" &&
				step.With["tags"] == "${{ steps.meta.outputs.tags }}"
		}
	}
	if !login || !metadata || !build {
		t.Fatalf("Docker action configuration incomplete: login=%t metadata=%t build=%t", login, metadata, build)
	}
	if strings.Contains(string(data), "docker push") || strings.Contains(string(data), "GHCR_TOKEN") {
		t.Fatal("image workflow should not use a custom publish script")
	}
}
