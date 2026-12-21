package teetls

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestProductionBuildContext(t *testing.T) {
	f, err := os.Open("deploy/Dockerfile.dockerignore")
	require.NoError(t, err)
	defer f.Close()
	patterns, err := ignorefile.ReadAll(f)
	require.NoError(t, err)
	matcher, err := patternmatcher.New(patterns)
	require.NoError(t, err)
	for _, profile := range []string{"staging-preview", "staging", "production"} {
		for _, file := range []string{"line.json", "pricing.json", "plugins/task.js"} {
			path := "teetls/deploy/profiles/" + profile + "/" + file
			excluded, err := matcher.MatchesOrParentMatches(path)
			require.NoError(t, err)
			require.True(t, excluded, path)
		}
	}
	for path, excluded := range map[string]bool{
		"go.mod": false, "go.sum": false, "teetls/line.go": false, "common/tee/tee.go": false,
		"teetls/cmd/shell/main.go": false, "teetls/internal/evidence/store.go": false,
		"teetls/deploy/production/line.json":    false,
		"teetls/deploy/production/pricing.json": false, "teetls/deploy/production/plugins/video.js": false,
		"teetls/deploy/production/.env":   true,
		"teetls/deploy/line.example.json": true, "teetls/deploy/routes.example.json": true,
		"teetls/tests/local/compose.yaml": true, "teetls/tests/local/routes.json": true,
		"teetls/line_test.go": true, "teetls/cmd/shell/main_test.go": true, "teetls/deploy/.env": true,
	} {
		got, err := matcher.MatchesOrParentMatches(path)
		require.NoError(t, err)
		require.Equal(t, excluded, got, path)
	}
}

func TestRenderChatPolicy(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "teetls-staging-v4")
	args := []string{"deploy/managed/render.py", "sha256:" + strings.Repeat("a", 64), dir}
	for _, bad := range []string{"TEETLS_READ_TOKEN", "NEWAPI_UPSTREAM_A_KEY\nB", "TEETLS_UPSTREAM_not_KEY"} {
		require.Error(t, exec.Command("python3", append(args, "--upstream-key", bad)...).Run())
	}
	keys := []string{"NEWAPI_UPSTREAM_A_KEY", "TEETLS_UPSTREAM_B_KEY"}
	for _, key := range keys {
		args = append(args, "--upstream-key", key)
	}
	out, err := exec.Command("python3", args...).CombinedOutput()
	require.NoError(t, err, string(out))
	b, err := os.ReadFile(filepath.Join(dir, "docker-compose.yml"))
	require.NoError(t, err)
	var doc struct {
		Services map[string]struct{ Environment map[string]string }
	}
	require.NoError(t, yaml.Unmarshal(b, &doc))
	b, err = os.ReadFile(filepath.Join(dir, "cvm.yaml"))
	require.NoError(t, err)
	var manifest struct{ Secrets []string }
	require.NoError(t, yaml.Unmarshal(b, &manifest))
	require.ElementsMatch(t, []string{UpstreamsEnv, keys[0], keys[1], "TEETLS_LINE_TOKEN", "TEETLS_READ_TOKEN", "TEETLS_PROOF_TOKEN"}, manifest.Secrets)
	for _, key := range append(keys, UpstreamsEnv) {
		var consumers []string
		for name, svc := range doc.Services {
			for _, value := range svc.Environment {
				if value == "${"+key+"}" {
					consumers = append(consumers, name)
				}
			}
		}
		if key == UpstreamsEnv {
			require.ElementsMatch(t, []string{"egress", "shell", "configure"}, consumers)
		} else {
			require.Equal(t, []string{"egress"}, consumers)
		}
	}
}
