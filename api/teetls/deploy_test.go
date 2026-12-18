package teetls

import (
	"os"
	"testing"

	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"
	"github.com/stretchr/testify/require"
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
