// vk_compute.c: runs a compute shader on the first Vulkan GPU whose name
// contains $VK_DEVICE (default "Venus") and checks every result on the CPU.
// Build in the container: cc -O2 -o vk_compute vk_compute.c -lvulkan
// On the macOS host (VK_DEVICE=Apple): cc -O2 -o vk_compute vk_compute.c
//   -I/opt/homebrew/include -L/opt/homebrew/lib -lvulkan
//
// The shader (vk_compute.comp, compiled with glslangValidator -V --vn):
//   each invocation applies an LCG step to v[i] `iters` times.
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>
#include <vulkan/vulkan.h>

const uint32_t vk_compute_spv[] = {
	0x07230203,0x00010000,0x0008000b,0x0000003f,0x00000000,0x00020011,0x00000001,0x0006000b,
	0x00000001,0x4c534c47,0x6474732e,0x3035342e,0x00000000,0x0003000e,0x00000000,0x00000001,
	0x0006000f,0x00000005,0x00000004,0x6e69616d,0x00000000,0x0000000b,0x00060010,0x00000004,
	0x00000011,0x00000100,0x00000001,0x00000001,0x00030003,0x00000002,0x000001c2,0x00040005,
	0x00000004,0x6e69616d,0x00000000,0x00030005,0x00000008,0x00000069,0x00080005,0x0000000b,
	0x475f6c67,0x61626f6c,0x766e496c,0x7461636f,0x496e6f69,0x00000044,0x00030005,0x00000011,
	0x00000050,0x00040006,0x00000011,0x00000000,0x0000006e,0x00050006,0x00000011,0x00000001,
	0x72657469,0x00000073,0x00030005,0x00000013,0x00000000,0x00030005,0x0000001e,0x00000078,
	0x00030005,0x00000020,0x00667542,0x00040006,0x00000020,0x00000000,0x00000076,0x00030005,
	0x00000022,0x00000000,0x00030005,0x00000027,0x0000006b,0x00040047,0x0000000b,0x0000000b,
	0x0000001c,0x00030047,0x00000011,0x00000002,0x00050048,0x00000011,0x00000000,0x00000023,
	0x00000000,0x00050048,0x00000011,0x00000001,0x00000023,0x00000004,0x00040047,0x0000001f,
	0x00000006,0x00000004,0x00030047,0x00000020,0x00000003,0x00050048,0x00000020,0x00000000,
	0x00000023,0x00000000,0x00040047,0x00000022,0x00000021,0x00000000,0x00040047,0x00000022,
	0x00000022,0x00000000,0x00040047,0x0000003e,0x0000000b,0x00000019,0x00020013,0x00000002,
	0x00030021,0x00000003,0x00000002,0x00040015,0x00000006,0x00000020,0x00000000,0x00040020,
	0x00000007,0x00000007,0x00000006,0x00040017,0x00000009,0x00000006,0x00000003,0x00040020,
	0x0000000a,0x00000001,0x00000009,0x0004003b,0x0000000a,0x0000000b,0x00000001,0x0004002b,
	0x00000006,0x0000000c,0x00000000,0x00040020,0x0000000d,0x00000001,0x00000006,0x0004001e,
	0x00000011,0x00000006,0x00000006,0x00040020,0x00000012,0x00000009,0x00000011,0x0004003b,
	0x00000012,0x00000013,0x00000009,0x00040015,0x00000014,0x00000020,0x00000001,0x0004002b,
	0x00000014,0x00000015,0x00000000,0x00040020,0x00000016,0x00000009,0x00000006,0x00020014,
	0x00000019,0x0003001d,0x0000001f,0x00000006,0x0003001e,0x00000020,0x0000001f,0x00040020,
	0x00000021,0x00000002,0x00000020,0x0004003b,0x00000021,0x00000022,0x00000002,0x00040020,
	0x00000024,0x00000002,0x00000006,0x0004002b,0x00000014,0x0000002e,0x00000001,0x0004002b,
	0x00000006,0x00000033,0x0019660d,0x0004002b,0x00000006,0x00000035,0x3c6ef35f,0x0004002b,
	0x00000006,0x0000003c,0x00000100,0x0004002b,0x00000006,0x0000003d,0x00000001,0x0006002c,
	0x00000009,0x0000003e,0x0000003c,0x0000003d,0x0000003d,0x00050036,0x00000002,0x00000004,
	0x00000000,0x00000003,0x000200f8,0x00000005,0x0004003b,0x00000007,0x00000008,0x00000007,
	0x0004003b,0x00000007,0x0000001e,0x00000007,0x0004003b,0x00000007,0x00000027,0x00000007,
	0x00050041,0x0000000d,0x0000000e,0x0000000b,0x0000000c,0x0004003d,0x00000006,0x0000000f,
	0x0000000e,0x0003003e,0x00000008,0x0000000f,0x0004003d,0x00000006,0x00000010,0x00000008,
	0x00050041,0x00000016,0x00000017,0x00000013,0x00000015,0x0004003d,0x00000006,0x00000018,
	0x00000017,0x000500ae,0x00000019,0x0000001a,0x00000010,0x00000018,0x000300f7,0x0000001c,
	0x00000000,0x000400fa,0x0000001a,0x0000001b,0x0000001c,0x000200f8,0x0000001b,0x000100fd,
	0x000200f8,0x0000001c,0x0004003d,0x00000006,0x00000023,0x00000008,0x00060041,0x00000024,
	0x00000025,0x00000022,0x00000015,0x00000023,0x0004003d,0x00000006,0x00000026,0x00000025,
	0x0003003e,0x0000001e,0x00000026,0x0003003e,0x00000027,0x0000000c,0x000200f9,0x00000028,
	0x000200f8,0x00000028,0x000400f6,0x0000002a,0x0000002b,0x00000000,0x000200f9,0x0000002c,
	0x000200f8,0x0000002c,0x0004003d,0x00000006,0x0000002d,0x00000027,0x00050041,0x00000016,
	0x0000002f,0x00000013,0x0000002e,0x0004003d,0x00000006,0x00000030,0x0000002f,0x000500b0,
	0x00000019,0x00000031,0x0000002d,0x00000030,0x000400fa,0x00000031,0x00000029,0x0000002a,
	0x000200f8,0x00000029,0x0004003d,0x00000006,0x00000032,0x0000001e,0x00050084,0x00000006,
	0x00000034,0x00000032,0x00000033,0x00050080,0x00000006,0x00000036,0x00000034,0x00000035,
	0x0003003e,0x0000001e,0x00000036,0x000200f9,0x0000002b,0x000200f8,0x0000002b,0x0004003d,
	0x00000006,0x00000037,0x00000027,0x00050080,0x00000006,0x00000038,0x00000037,0x0000002e,
	0x0003003e,0x00000027,0x00000038,0x000200f9,0x00000028,0x000200f8,0x0000002a,0x0004003d,
	0x00000006,0x00000039,0x00000008,0x0004003d,0x00000006,0x0000003a,0x0000001e,0x00060041,
	0x00000024,0x0000003b,0x00000022,0x00000015,0x00000039,0x0003003e,0x0000003b,0x0000003a,
	0x000100fd,0x00010038
};

#define CHECK(x)                                                              \
	do {                                                                      \
		VkResult r_ = (x);                                                    \
		if (r_ != VK_SUCCESS) {                                               \
			fprintf(stderr, "%s:%d: %s = %d\n", __FILE__, __LINE__, #x, r_); \
			exit(1);                                                          \
		}                                                                     \
	} while (0)

static double now(void) {
	struct timespec t;
	clock_gettime(CLOCK_MONOTONIC, &t);
	return t.tv_sec + t.tv_nsec / 1e9;
}

int main(int argc, char **argv) {
	const uint32_t n = argc > 1 ? atoi(argv[1]) : 1 << 22;
	const uint32_t iters = argc > 2 ? atoi(argv[2]) : 1000;
	const char *want = getenv("VK_DEVICE") ? getenv("VK_DEVICE") : "Venus";
	double t0 = now();

	VkApplicationInfo app = {.sType = VK_STRUCTURE_TYPE_APPLICATION_INFO, .apiVersion = VK_API_VERSION_1_1};
	VkInstanceCreateInfo ici = {.sType = VK_STRUCTURE_TYPE_INSTANCE_CREATE_INFO, .pApplicationInfo = &app};
#ifdef __APPLE__ // built on the host for comparison: MoltenVK is a portability driver
	const char *ext = VK_KHR_PORTABILITY_ENUMERATION_EXTENSION_NAME;
	ici.flags = VK_INSTANCE_CREATE_ENUMERATE_PORTABILITY_BIT_KHR;
	ici.enabledExtensionCount = 1;
	ici.ppEnabledExtensionNames = &ext;
#endif
	VkInstance inst;
	CHECK(vkCreateInstance(&ici, NULL, &inst));

	uint32_t count = 8;
	VkPhysicalDevice pds[8];
	CHECK(vkEnumeratePhysicalDevices(inst, &count, pds));
	VkPhysicalDevice pd = VK_NULL_HANDLE;
	VkPhysicalDeviceProperties props;
	for (uint32_t i = 0; i < count; i++) {
		vkGetPhysicalDeviceProperties(pds[i], &props);
		if (strstr(props.deviceName, want)) {
			pd = pds[i];
			break;
		}
	}
	if (!pd) {
		fprintf(stderr, "no device matching \"%s\"\n", want);
		return 1;
	}
	printf("device: %s\n", props.deviceName);

	uint32_t qcount = 16;
	VkQueueFamilyProperties qf[16];
	vkGetPhysicalDeviceQueueFamilyProperties(pd, &qcount, qf);
	uint32_t family = UINT32_MAX;
	for (uint32_t i = 0; i < qcount; i++)
		if (qf[i].queueFlags & VK_QUEUE_COMPUTE_BIT) {
			family = i;
			break;
		}
	float prio = 1;
	VkDeviceQueueCreateInfo qci = {.sType = VK_STRUCTURE_TYPE_DEVICE_QUEUE_CREATE_INFO, .queueFamilyIndex = family, .queueCount = 1, .pQueuePriorities = &prio};
	VkDeviceCreateInfo dci = {.sType = VK_STRUCTURE_TYPE_DEVICE_CREATE_INFO, .queueCreateInfoCount = 1, .pQueueCreateInfos = &qci};
	VkDevice dev;
	CHECK(vkCreateDevice(pd, &dci, NULL, &dev));
	VkQueue queue;
	vkGetDeviceQueue(dev, family, 0, &queue);
	double t1 = now();

	// A host-visible, coherent storage buffer.
	VkDeviceSize size = (VkDeviceSize)n * 4;
	VkBufferCreateInfo bci = {.sType = VK_STRUCTURE_TYPE_BUFFER_CREATE_INFO, .size = size, .usage = VK_BUFFER_USAGE_STORAGE_BUFFER_BIT};
	VkBuffer buf;
	CHECK(vkCreateBuffer(dev, &bci, NULL, &buf));
	VkMemoryRequirements req;
	vkGetBufferMemoryRequirements(dev, buf, &req);
	VkPhysicalDeviceMemoryProperties mp;
	vkGetPhysicalDeviceMemoryProperties(pd, &mp);
	const VkMemoryPropertyFlags wantFlags = VK_MEMORY_PROPERTY_HOST_VISIBLE_BIT | VK_MEMORY_PROPERTY_HOST_COHERENT_BIT;
	uint32_t type = UINT32_MAX;
	for (uint32_t i = 0; i < mp.memoryTypeCount; i++)
		if ((req.memoryTypeBits & (1u << i)) && (mp.memoryTypes[i].propertyFlags & wantFlags) == wantFlags) {
			type = i;
			break;
		}
	VkMemoryAllocateInfo mai = {.sType = VK_STRUCTURE_TYPE_MEMORY_ALLOCATE_INFO, .allocationSize = req.size, .memoryTypeIndex = type};
	VkDeviceMemory mem;
	CHECK(vkAllocateMemory(dev, &mai, NULL, &mem));
	CHECK(vkBindBufferMemory(dev, buf, mem, 0));
	uint32_t *v;
	CHECK(vkMapMemory(dev, mem, 0, size, 0, (void **)&v));
	for (uint32_t i = 0; i < n; i++)
		v[i] = i;

	VkShaderModuleCreateInfo smi = {.sType = VK_STRUCTURE_TYPE_SHADER_MODULE_CREATE_INFO, .codeSize = sizeof(vk_compute_spv), .pCode = vk_compute_spv};
	VkShaderModule sm;
	CHECK(vkCreateShaderModule(dev, &smi, NULL, &sm));
	VkDescriptorSetLayoutBinding b = {.binding = 0, .descriptorType = VK_DESCRIPTOR_TYPE_STORAGE_BUFFER, .descriptorCount = 1, .stageFlags = VK_SHADER_STAGE_COMPUTE_BIT};
	VkDescriptorSetLayoutCreateInfo dsli = {.sType = VK_STRUCTURE_TYPE_DESCRIPTOR_SET_LAYOUT_CREATE_INFO, .bindingCount = 1, .pBindings = &b};
	VkDescriptorSetLayout dsl;
	CHECK(vkCreateDescriptorSetLayout(dev, &dsli, NULL, &dsl));
	VkPushConstantRange pcr = {.stageFlags = VK_SHADER_STAGE_COMPUTE_BIT, .size = 8};
	VkPipelineLayoutCreateInfo pli = {.sType = VK_STRUCTURE_TYPE_PIPELINE_LAYOUT_CREATE_INFO, .setLayoutCount = 1, .pSetLayouts = &dsl, .pushConstantRangeCount = 1, .pPushConstantRanges = &pcr};
	VkPipelineLayout pl;
	CHECK(vkCreatePipelineLayout(dev, &pli, NULL, &pl));
	VkComputePipelineCreateInfo cpi = {
		.sType = VK_STRUCTURE_TYPE_COMPUTE_PIPELINE_CREATE_INFO,
		.stage = {.sType = VK_STRUCTURE_TYPE_PIPELINE_SHADER_STAGE_CREATE_INFO, .stage = VK_SHADER_STAGE_COMPUTE_BIT, .module = sm, .pName = "main"},
		.layout = pl,
	};
	VkPipeline pipe;
	CHECK(vkCreateComputePipelines(dev, VK_NULL_HANDLE, 1, &cpi, NULL, &pipe));
	VkDescriptorPoolSize ps = {.type = VK_DESCRIPTOR_TYPE_STORAGE_BUFFER, .descriptorCount = 1};
	VkDescriptorPoolCreateInfo dpi = {.sType = VK_STRUCTURE_TYPE_DESCRIPTOR_POOL_CREATE_INFO, .maxSets = 1, .poolSizeCount = 1, .pPoolSizes = &ps};
	VkDescriptorPool dp;
	CHECK(vkCreateDescriptorPool(dev, &dpi, NULL, &dp));
	VkDescriptorSetAllocateInfo dsai = {.sType = VK_STRUCTURE_TYPE_DESCRIPTOR_SET_ALLOCATE_INFO, .descriptorPool = dp, .descriptorSetCount = 1, .pSetLayouts = &dsl};
	VkDescriptorSet ds;
	CHECK(vkAllocateDescriptorSets(dev, &dsai, &ds));
	VkDescriptorBufferInfo dbi = {.buffer = buf, .range = VK_WHOLE_SIZE};
	VkWriteDescriptorSet w = {.sType = VK_STRUCTURE_TYPE_WRITE_DESCRIPTOR_SET, .dstSet = ds, .descriptorCount = 1, .descriptorType = VK_DESCRIPTOR_TYPE_STORAGE_BUFFER, .pBufferInfo = &dbi};
	vkUpdateDescriptorSets(dev, 1, &w, 0, NULL);

	VkCommandPoolCreateInfo cpci = {.sType = VK_STRUCTURE_TYPE_COMMAND_POOL_CREATE_INFO, .queueFamilyIndex = family};
	VkCommandPool cp;
	CHECK(vkCreateCommandPool(dev, &cpci, NULL, &cp));
	VkCommandBufferAllocateInfo cbai = {.sType = VK_STRUCTURE_TYPE_COMMAND_BUFFER_ALLOCATE_INFO, .commandPool = cp, .level = VK_COMMAND_BUFFER_LEVEL_PRIMARY, .commandBufferCount = 1};
	VkCommandBuffer cb;
	CHECK(vkAllocateCommandBuffers(dev, &cbai, &cb));
	VkCommandBufferBeginInfo cbbi = {.sType = VK_STRUCTURE_TYPE_COMMAND_BUFFER_BEGIN_INFO};
	CHECK(vkBeginCommandBuffer(cb, &cbbi));
	vkCmdBindPipeline(cb, VK_PIPELINE_BIND_POINT_COMPUTE, pipe);
	vkCmdBindDescriptorSets(cb, VK_PIPELINE_BIND_POINT_COMPUTE, pl, 0, 1, &ds, 0, NULL);
	uint32_t pc[2] = {n, iters};
	vkCmdPushConstants(cb, pl, VK_SHADER_STAGE_COMPUTE_BIT, 0, 8, pc);
	vkCmdDispatch(cb, (n + 255) / 256, 1, 1);
	VkMemoryBarrier mb = {.sType = VK_STRUCTURE_TYPE_MEMORY_BARRIER, .srcAccessMask = VK_ACCESS_SHADER_WRITE_BIT, .dstAccessMask = VK_ACCESS_HOST_READ_BIT};
	vkCmdPipelineBarrier(cb, VK_PIPELINE_STAGE_COMPUTE_SHADER_BIT, VK_PIPELINE_STAGE_HOST_BIT, 0, 1, &mb, 0, NULL, 0, NULL);
	CHECK(vkEndCommandBuffer(cb));
	VkFenceCreateInfo fci = {.sType = VK_STRUCTURE_TYPE_FENCE_CREATE_INFO};
	VkFence fence;
	CHECK(vkCreateFence(dev, &fci, NULL, &fence));
	double t2 = now();
	VkSubmitInfo si = {.sType = VK_STRUCTURE_TYPE_SUBMIT_INFO, .commandBufferCount = 1, .pCommandBuffers = &cb};
	CHECK(vkQueueSubmit(queue, 1, &si, fence));
	CHECK(vkWaitForFences(dev, 1, &fence, VK_TRUE, UINT64_MAX));
	double t3 = now();

	// Submit + wait round trips with an empty batch of work.
	const int trips = 100;
	for (int i = 0; i < trips; i++) {
		CHECK(vkResetFences(dev, 1, &fence));
		CHECK(vkQueueSubmit(queue, 0, NULL, fence));
		CHECK(vkWaitForFences(dev, 1, &fence, VK_TRUE, UINT64_MAX));
	}
	double t4 = now();

	uint32_t bad = 0;
	for (uint32_t i = 0; i < n; i++) {
		uint32_t x = i;
		for (uint32_t k = 0; k < iters; k++)
			x = x * 1664525u + 1013904223u;
		if (v[i] != x && bad++ < 5)
			fprintf(stderr, "v[%u] = %#x, want %#x\n", i, v[i], x);
	}
	printf("init %.1f ms, setup %.1f ms, dispatch of %u x %u steps %.1f ms (%.1f Gsteps/s), empty submit+wait %.1f us\n",
	       (t1 - t0) * 1e3, (t2 - t1) * 1e3, n, iters, (t3 - t2) * 1e3, (double)n * iters / (t3 - t2) / 1e9,
	       (t4 - t3) / trips * 1e6);
	if (bad) {
		printf("FAIL: %u wrong values\n", bad);
		return 1;
	}
	printf("PASS\n");
	vkDestroyDevice(dev, NULL);
	vkDestroyInstance(inst, NULL);
	return 0;
}
