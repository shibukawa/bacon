#version 450
// A quad of the window (rect: left, top, right, bottom in clip space),
// drawn as a strip of four corners (top left, top right, bottom left,
// bottom right), each with its point of the texture.
layout(push_constant) uniform Quad {
	vec4 rect;
	vec2 uv[4];
	vec4 flags; // x: swap R and B; y: opaque
} q;
layout(location = 0) out vec2 uv;
void main() {
	vec2 c = vec2(gl_VertexIndex & 1, gl_VertexIndex >> 1);
	gl_Position = vec4(mix(q.rect.xy, q.rect.zw, c), 0.0, 1.0);
	// The corners make a parallelogram (the texture turned or flipped): the
	// point of each follows from three of them. No dynamic index into the
	// push constants: RADV read uv[gl_VertexIndex] as uv[0] for each corner.
	uv = q.uv[0] + c.x * (q.uv[1] - q.uv[0]) + c.y * (q.uv[2] - q.uv[0]);
}
