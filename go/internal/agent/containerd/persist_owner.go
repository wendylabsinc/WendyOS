package containerd

import (
	"go.uber.org/zap"

	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
)

// chownPersistVolumes gives a new container's persistent volumes to its
// non-root user (see localoci.ChownVolume). It is best-effort, like creating
// the volume's directory: the container already replaced the previous version,
// and failing here would leave the app down over a volume it may never write
// to. A volume that could not be handed over is tried again on the next deploy.
func (c *Client) chownPersistVolumes(containerName string, volumes []string, user localoci.User) {
	for _, dir := range volumes {
		fields := []zap.Field{
			zap.String("container_name", containerName), zap.String("volume", dir),
			zap.Uint32("uid", user.UID), zap.Uint32("gid", user.GID),
		}
		changed, err := localoci.ChownVolume(dir, user.UID, user.GID)
		switch {
		case err != nil:
			c.logger.Warn("Could not give persistent volume to the app's user; it keeps its previous owner until the next deploy",
				append(fields, zap.Error(err))...)
		case changed:
			c.logger.Info("Gave persistent volume to the app's user", fields...)
		}
	}
}
