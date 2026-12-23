#include <algorithm>
#include <cmath>
#include <vector>

// The plane perpendicular to the captured surface normal gives each Gaussian
// its footprint. Normalize its color using only points near the front surface.
namespace {
struct Footprint {
  int point;
  float u, v, depth;
  float inverse_xx, inverse_xy, inverse_yy;
  int left, right, top, bottom;

  template <typename Visit> void pixels(int width, Visit visit) const {
    for (int row = top; row <= bottom; ++row) {
      const float dy = row - v;
      for (int col = left; col <= right; ++col) {
        const float dx = col - u;
        const float radius2 = inverse_xx * dx * dx + 2 * inverse_xy * dx * dy +
                              inverse_yy * dy * dy;
        if (radius2 < 3.24f)
          visit(row * width + col, radius2);
      }
    }
  }
};
} // namespace

// cloud rows contain XYZ, unit normal, sigma (metres), BGR. The camera uses
// the scan's display axes: Z up, yaw counterclockwise from +X, pitch up.
extern "C" void render(const float *cloud, int count, const float *camera,
                       int width, int height, float focal, float *image,
                       float *depth) {
  const float cy = std::cos(camera[3]), sy = std::sin(camera[3]);
  const float cp = std::cos(camera[4]), sp = std::sin(camera[4]);
  const int pixels = width * height;
  std::fill(depth, depth + pixels, 1e8f);
  std::fill(image, image + pixels * 4, 0.f);
  std::vector<Footprint> footprints;
  footprints.reserve(count / 2);
  for (int i = 0; i < count; ++i) {
    const float *point = cloud + 10 * i;
    const float x = point[0] - camera[0], y = point[1] - camera[1];
    const float z = point[2] - camera[2], forward = cy * x + sy * y;
    const float distance = cp * forward + sp * z;
    if (distance < .09f)
      continue;
    const float nx = (sy * x - cy * y) / distance;
    const float ny = (sp * forward - cp * z) / distance;
    if (std::abs(nx) > (width * .5f + 25) / focal ||
        std::abs(ny) > (height * .5f + 25) / focal)
      continue;

    const float u = focal * nx + (width - 1) * .5f;
    const float v = focal * ny + (height - 1) * .5f;
    const float normal_forward = cy * point[3] + sy * point[4];
    const float normal_depth = cp * normal_forward + sp * point[5];
    const float normal_x = sy * point[3] - cy * point[4] - nx * normal_depth;
    const float normal_y =
        sp * normal_forward - cp * point[5] - ny * normal_depth;
    const float size = std::min(80.f, focal * point[6] / distance);
    const float xx =
        size * size * std::max(.08f, 1 + nx * nx - .95f * normal_x * normal_x) +
        .8f;
    const float xy = size * size * (nx * ny - .95f * normal_x * normal_y);
    const float yy =
        size * size * std::max(.08f, 1 + ny * ny - .95f * normal_y * normal_y) +
        .8f;
    const float det = xx * yy - xy * xy;
    if (det < .02f)
      continue;
    const float rx = std::min(100.f, 1.8f * std::sqrt(xx));
    const float ry = std::min(100.f, 1.8f * std::sqrt(yy));
    footprints.push_back({i, u, v, distance, yy / det, -xy / det, xx / det,
                          std::max(0, int(std::floor(u - rx))),
                          std::min(width - 1, int(std::ceil(u + rx))),
                          std::max(0, int(std::floor(v - ry))),
                          std::min(height - 1, int(std::ceil(v + ry)))});
  }
  for (const auto &f : footprints)
    f.pixels(width,
             [&](int j, float) { depth[j] = std::min(depth[j], f.depth); });

  for (const auto &f : footprints) {
    const float *bgr = cloud + 10 * f.point + 7;
    f.pixels(width, [&](int j, float radius2) {
      if (f.depth > depth[j] + .13f)
        return;
      const float weight = std::max(.02f, 1.f - radius2 / 3.25f);
      for (int channel = 0; channel < 3; ++channel)
        image[4 * j + channel] += weight * bgr[channel];
      image[4 * j + 3] += weight;
    });
  }
  for (int j = 0; j < pixels; ++j) {
    float *rgba = image + j * 4;
    if (rgba[3] > 0)
      for (int channel = 0; channel < 3; ++channel)
        rgba[channel] /= rgba[3];
  }
}
