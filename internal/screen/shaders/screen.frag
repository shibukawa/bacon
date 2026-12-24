#version 450

// The frame, whose image view puts R and B in their place and makes it
// opaque.
layout(binding = 0) uniform sampler2D frame;

layout(location = 0) in vec2 uv;
layout(location = 0) out vec4 color;

void main() {
	color = texture(frame, uv);
}
