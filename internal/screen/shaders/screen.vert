#version 450

// The screen covers the viewport, a triangle strip of its four corners:
// top left, top right, bottom left, bottom right. Each corner shows the
// point of the frame that the viewer gives it, which turns the screen
// with the device.
layout(push_constant) uniform Corners {
	vec2 uv[4];
} corners;

layout(location = 0) out vec2 uv;

void main() {
	vec2 p = vec2(float(gl_VertexIndex & 1), float(gl_VertexIndex >> 1));
	uv = corners.uv[gl_VertexIndex];
	gl_Position = vec4(p * 2.0 - 1.0, 0.0, 1.0);
}
