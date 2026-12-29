package run

import (
	"testing"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

func TestDockerImageNameIncludesRevisionAndBuildOptions(t *testing.T) {
	all := &config.Object{}
	all.Set("project_id", int64(1))
	base := &dockerSpec{image: "alpine:latest", build: []string{"true"}, buildOptions: []string{"--build-arg", "var1=test1"}}
	same := dockerImageName(all, base, "one")
	if same != dockerImageName(all, base, "one") {
		t.Fatal("identical revision and build options changed the image name")
	}
	changedArg := &dockerSpec{image: "alpine:latest", build: []string{"true"}, buildOptions: []string{"--build-arg", "var1=test2"}}
	if dockerImageName(all, changedArg, "one") == same {
		t.Fatal("changing only a build arg reused the image name")
	}
	if dockerImageName(all, base, "two") == same {
		t.Fatal("changing only the revision reused the image name")
	}
}
