import Metal
@preconcurrency import SceneKit
import simd

/// One mesh with four vertices per Gaussian. The vertex shader projects its
/// 3D covariance into a screen-space ellipse, including when viewed edge-on.
final class SiteGaussianRenderer: NSObject, SCNSceneRendererDelegate {
    let node = SCNNode()
    private let centers: [SIMD3<Float>]
    private let sources: [SCNGeometrySource]
    private let material = SCNMaterial()
    private var lastDirection = SIMD3<Float>.zero

    init(splats: [SiteGaussian], device: MTLDevice) throws {
        centers = splats.map(\.center)
        var vertices = [Float]()
        vertices.reserveCapacity(splats.count * 4 * 11)
        for splat in splats {
            let axis = splat.normal * splat.sigma
            for uv: SIMD2<Float> in [SIMD2(-1, -1), SIMD2(1, -1), SIMD2(1, 1), SIMD2(-1, 1)] {
                vertices += [
                    splat.center.x, splat.center.y, splat.center.z, axis.x, axis.y, axis.z,
                    splat.rgb.x, splat.rgb.y, splat.rgb.z, uv.x, uv.y,
                ]
            }
        }
        let data = vertices.withUnsafeBytes { Data($0) }
        func source(
            _ semantic: SCNGeometrySource.Semantic,
            _ offset: Int,
            _ components: Int
        ) -> SCNGeometrySource {
            SCNGeometrySource(
                data: data,
                semantic: semantic,
                vectorCount: splats.count * 4,
                usesFloatComponents: true,
                componentsPerVector: components,
                bytesPerComponent: 4,
                dataOffset: offset * 4,
                dataStride: 44
            )
        }
        sources = [
            source(.vertex, 0, 3), source(.normal, 3, 3), source(.color, 6, 3),
            source(.texcoord, 9, 2),
        ]
        let program = SCNProgram()
        program.library = try device.makeLibrary(source: Self.shader, options: nil)
        program.vertexFunctionName = "wendyGaussianVertex"
        program.fragmentFunctionName = "wendyGaussianFragment"
        program.isOpaque = false
        material.program = program
        material.isDoubleSided = true
        material.blendMode = .alpha
        material.writesToDepthBuffer = false
        super.init()
        node.name = "appearance:gaussians"
        node.categoryBitMask = 1 << 30
        sort(along: SIMD3(0, 0, -1))
    }

    func renderer(_ renderer: SCNSceneRenderer, updateAtTime time: TimeInterval) {
        guard !node.isHidden, let camera = renderer.pointOfView else { return }
        let direction = camera.presentation.simdWorldFront
        if simd_dot(lastDirection, direction) < 0.9998 { sort(along: direction) }
    }

    private func sort(along direction: SIMD3<Float>) {
        // Translation adds a constant to all view depths; only rotation changes ordering.
        let depths = centers.map { simd_dot($0, direction) }
        guard let low = depths.min(), let high = depths.max() else { return }
        let scale = 1023 / max(0.0001, high - low)
        var counts = [Int](repeating: 0, count: 1024)
        let bins = depths.map { min(1023, max(0, Int((high - $0) * scale))) }
        for bin in bins { counts[bin] += 1 }
        var offset = 0
        for i in counts.indices {
            let count = counts[i]
            counts[i] = offset
            offset += count
        }
        var indices = [UInt32](repeating: 0, count: centers.count * 6)
        for (i, bin) in bins.enumerated() {
            let j = counts[bin] * 6
            let v = UInt32(i * 4)
            indices[j] = v
            indices[j + 1] = v + 1
            indices[j + 2] = v + 2
            indices[j + 3] = v
            indices[j + 4] = v + 2
            indices[j + 5] = v + 3
            counts[bin] += 1
        }
        let element = SCNGeometryElement(indices: indices, primitiveType: .triangles)
        let geometry = SCNGeometry(sources: sources, elements: [element])
        geometry.materials = [material]
        node.geometry = geometry
        lastDirection = direction
    }

    private static let shader = """
        #include <metal_stdlib>
        // Attribute slots from SceneKit/scn_metal for runtime Metal compilation.
        using namespace metal;
        struct Vertex {
            float3 center [[attribute(0)]];
            float3 axis [[attribute(1)]];
            float3 rgb [[attribute(3)]];
            float2 corner [[attribute(6)]];
        };
        struct Node { float4x4 modelViewProjectionTransform; };
        struct Pixel { float4 clip [[position]]; float3 rgb; float2 uv; };
        vertex Pixel wendyGaussianVertex(Vertex v [[stage_in]], constant Node &scn_node [[buffer(1)]]) {
            float4x4 m = scn_node.modelViewProjectionTransform;
            float4 clip = m * float4(v.center, 1);
            float3 n = normalize(v.axis);
            float sigma = length(v.axis);
            // Jacobian of perspective divide. Covariance is sigma²(I - 0.96 nnᵀ):
            // two tangent deviations of sigma, normal deviation of 0.2 sigma.
            float w = max(clip.w, 1e-5f);
            float3 dw = float3(m[0].w,m[1].w,m[2].w);
            float3 dx = (float3(m[0].x,m[1].x,m[2].x) - clip.x/w*dw)*sigma/w;
            float3 dy = (float3(m[0].y,m[1].y,m[2].y) - clip.y/w*dw)*sigma/w;
            float nx = dot(dx,n), ny = dot(dy,n);
            float a = sqrt(max(dot(dx,dx)-0.96f*nx*nx, 1e-16f));
            float b = (dot(dx,dy)-0.96f*nx*ny)/a;
            float c = sqrt(max(dot(dy,dy)-0.96f*ny*ny-b*b, 1e-16f));
            float2 uv = v.corner*3;
            clip.xy += w*float2(a*uv.x, b*uv.x+c*uv.y);
            return {clip, select(v.rgb/12.92f, pow((v.rgb+0.055f)/1.055f,float3(2.4f)), v.rgb>0.04045f), uv};
        }
        fragment float4 wendyGaussianFragment(Pixel p [[stage_in]]) {
            float r2 = dot(p.uv,p.uv);
            if (r2 > 9) discard_fragment();
            return float4(p.rgb, 0.97f*exp(-0.5f*r2));
        }
        """
}
