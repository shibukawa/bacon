#version 450
layout(push_constant) uniform Quad {
	vec4 rect;
	vec2 uv[4];
	vec4 flags; // x: swap R and B; y: opaque
} q;
layout(set = 0, binding = 0) uniform sampler2D tex;
layout(location = 0) in vec2 uv;
layout(location = 0) out vec4 color;
void main() {
	vec4 c = texture(tex, uv);
	if (q.flags.x > 0.5) c = c.bgra;
	if (q.flags.y > 0.5) c.a = 1.0;
	color = c; // premultiplied
}
