package commands

import (
	"context"
	"errors"

	"github.com/wendylabsinc/wendy/go/internal/shared/buildpreflight"
	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"
)

// resolveOCIExportBuilder resolves the builder an OCI-layout export will use,
// applying the on-device BuildKit default that an unset --builder gets when no
// docker is present. Returns normalizeImageBuilder's error for unknown builders.
func resolveOCIExportBuilder(builder string) (string, error) {
	name, err := buildpreflight.ResolveWithLookup(builder, imagebuild.ImageBuilderLookPath)
	return name, builderError(builder, err)
}

// lockOCILayoutDir serializes use of a persistent layout directory across
// wendy processes (build → read → push → GC). The lock file sits NEXT TO the
// directory (dir+".lock") so a self-heal RemoveAll(dir) never deletes a held
// lock. Returns a release func; calling it more than once is harmless.
func lockOCILayoutDir(ctx context.Context, dir string) (func(), error) {
	return imagebuild.LockOCILayoutDirNotify(ctx, dir, nil)
}

// isImageBuildFailure reports whether err (or anything it wraps) is an
// imageBuildFailedError, i.e. the Dockerfile build itself failed.
func isImageBuildFailure(err error) bool {
	var bErr *imagebuild.ImageBuildFailedError
	return errors.As(err, &bErr)
}
