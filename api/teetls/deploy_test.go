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
	for _, profile := range []string{"staging", "production"} {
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
	for _, bad := range []string{"TEETLS_READ_TOKEN", "NEWAPI_UPSTREAM_A_KEY", "TEETLS_UPSTREAM_0G_PC_KEY", "TEETLS_UPSTREAM_A_KEY\nB", "TEETLS_UPSTREAM_not_KEY"} {
		require.Error(t, exec.Command("python3", append(args, "--upstream-key", bad)...).Run())
	}
	require.Error(t, exec.Command("python3", append(args, "--isolate-egress")...).Run())
	require.Error(t, exec.Command("python3", append(args, "--preview-drain")...).Run())
	keys := []string{"TEETLS_UPSTREAM_A_KEY", "TEETLS_UPSTREAM_B_KEY"}
	for _, key := range keys {
		args = append(args, "--upstream-key", key)
	}
	out, err := exec.Command("python3", args...).CombinedOutput()
	require.NoError(t, err, string(out))
	b, err := os.ReadFile(filepath.Join(dir, "docker-compose.yml"))
	require.NoError(t, err)
	require.Equal(t, 5, strings.Count(string(b), "ghcr.io/0gfoundation/teetls@"+args[1]))
	require.NotContains(t, string(b), "TEETLS_PREVIEW_DRAIN")
	var doc struct {
		Services map[string]struct {
			Environment map[string]string
			Networks    []string
		}
		Networks map[string]struct{ Internal bool }
	}
	require.NoError(t, yaml.Unmarshal(b, &doc))
	require.Equal(t, []string{"vendor", "internet"}, doc.Services["egress"].Networks)
	require.True(t, doc.Networks["vendor"].Internal)
	require.Contains(t, doc.Networks, "internet")
	b, err = os.ReadFile(filepath.Join(dir, "cvm.yaml"))
	require.NoError(t, err)
	var manifest struct{ Secrets []string }
	require.NoError(t, yaml.Unmarshal(b, &manifest))
	require.ElementsMatch(t, []string{UpstreamsEnv, keys[0], keys[1], "TEETLS_LINE_TOKEN", "TEETLS_READ_TOKEN"}, manifest.Secrets)
	for _, key := range append(keys, UpstreamsEnv) {
		var consumers []string
		for name, svc := range doc.Services {
			for _, value := range svc.Environment {
				if value == "${"+key+"}" {
					consumers = append(consumers, name)
				}
			}
		}
		require.Equal(t, []string{"egress"}, consumers)
	}
}

func TestRuntimeRenderIsolation(t *testing.T) {
	for _, admin := range []bool{false, true} {
		dir := filepath.Join(t.TempDir(), "teetls-staging-v9")
		args := []string{"deploy/managed/render.py", "sha256:" + strings.Repeat("a", 64), dir, "--enable-drain", "--upstream-key", "TEETLS_UPSTREAM_A_KEY"}
		if admin {
			args = append(args, "--enable-admin")
		}
		require.NoError(t, exec.Command("python3", args...).Run())
		raw, err := os.ReadFile(filepath.Join(dir, "docker-compose.yml"))
		require.NoError(t, err)
		var doc struct {
			Services map[string]struct {
				Environment map[string]string
				Volumes     []string
				Command     []string
				Restart     string
				Healthcheck struct{ Test []string }
			}
		}
		require.NoError(t, yaml.Unmarshal(raw, &doc))
		for name, service := range doc.Services {
			_, has := service.Environment[AdminEnv]
			require.Equal(t, admin && name == "shell", has, name)
			require.Equal(t, admin && (name == "shell" || name == "egress"), service.Environment["TEETLS_RUNTIME"] == "1", name)
			require.Equal(t, name == "egress", service.Environment["TEETLS_UPSTREAM_A_KEY"] != "", name)
		}
		c := doc.Services["configure"]
		require.Equal(t, !admin, strings.Contains(strings.Join(c.Volumes, " "), "evidence:"))
		if admin {
			require.ElementsMatch(t, []string{"admin:/admin:ro", "tokens:/tokens"}, c.Volumes)
		}
		if admin {
			require.Equal(t, "manage", c.Command[1])
			require.Equal(t, "unless-stopped", c.Restart)
			require.Contains(t, c.Healthcheck.Test, configureSocket)
		} else {
			require.Equal(t, "provision", c.Command[1])
			require.Equal(t, "no", c.Restart)
		}
		raw, err = os.ReadFile(filepath.Join(dir, "cvm.yaml"))
		require.NoError(t, err)
		require.Equal(t, admin, strings.Contains(string(raw), AdminEnv))
	}
}
