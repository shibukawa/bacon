// vk_freed.c: memory of the GPU that is freed while another process still has
// it mapped (a child after fork). The child must be able to go on, reading
// and writing some memory or other, and the container with it.
// Build in the container: cc -O2 -o vk_freed vk_freed.c -lvulkan
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/wait.h>
#include <unistd.h>
#include <vulkan/vulkan.h>

#define CHECK(x) do { VkResult r_ = (x); if (r_) { fprintf(stderr, "%s = %d\n", #x, r_); exit(1); } } while (0)

int main(void) {
	VkInstanceCreateInfo ici = {.sType = VK_STRUCTURE_TYPE_INSTANCE_CREATE_INFO};
	VkInstance inst;
	CHECK(vkCreateInstance(&ici, NULL, &inst));
	uint32_t count = 1;
	VkPhysicalDevice pd;
	vkEnumeratePhysicalDevices(inst, &count, &pd);
	float prio = 1;
	VkDeviceQueueCreateInfo qci = {.sType = VK_STRUCTURE_TYPE_DEVICE_QUEUE_CREATE_INFO, .queueCount = 1, .pQueuePriorities = &prio};
	VkDeviceCreateInfo dci = {.sType = VK_STRUCTURE_TYPE_DEVICE_CREATE_INFO, .queueCreateInfoCount = 1, .pQueueCreateInfos = &qci};
	VkDevice dev;
	CHECK(vkCreateDevice(pd, &dci, NULL, &dev));
	VkPhysicalDeviceMemoryProperties mp;
	vkGetPhysicalDeviceMemoryProperties(pd, &mp);
	for (uint32_t t = 0; t < mp.memoryTypeCount; t++) {
		if (!(mp.memoryTypes[t].propertyFlags & VK_MEMORY_PROPERTY_HOST_VISIBLE_BIT))
			continue;
		const size_t size = 16 << 20;
		VkMemoryAllocateInfo mai = {.sType = VK_STRUCTURE_TYPE_MEMORY_ALLOCATE_INFO, .allocationSize = size, .memoryTypeIndex = t};
		VkDeviceMemory mem;
		char *p;
		CHECK(vkAllocateMemory(dev, &mai, NULL, &mem));
		CHECK(vkMapMemory(dev, mem, 0, size, 0, (void **)&p));
		memset(p, 'a', size);
		int go[2];
		pipe(go);
		pid_t child = fork();
		if (!child) {
			char c;
			read(go[0], &c, 1);
			FILE *null = fopen("/dev/null", "w");
			unsigned sum = 0;
			for (int round = 0; round < 300; round++) {
				for (size_t i = 0; i < size; i += 4096)
					sum += p[i]++;
				write(fileno(null), p, 1 << 20); // bacon itself reads it
				usleep(1000);
			}
			_exit(0);
		}
		write(go[1], "x", 1);
		usleep(50000);
		vkFreeMemory(dev, mem, NULL);
		for (int i = 0; i < 20; i++) { // what the driver may put there next
			CHECK(vkAllocateMemory(dev, &mai, NULL, &mem));
			CHECK(vkMapMemory(dev, mem, 0, size, 0, (void **)&p));
			memset(p, 'b', size);
			usleep(5000);
			for (size_t k = 0; k < size; k += 4096)
				if (p[k] != 'b') {
					printf("FAIL: the child writes to other memory\n");
					return 1;
				}
			vkFreeMemory(dev, mem, NULL);
		}
		int st;
		waitpid(child, &st, 0);
		printf("type %u (flags %#x): child %s %d\n", t, mp.memoryTypes[t].propertyFlags,
		       WIFSIGNALED(st) ? "killed by signal" : "exit", WIFSIGNALED(st) ? WTERMSIG(st) : WEXITSTATUS(st));
		if (st)
			return 1;
	}
	printf("PASS\n");
	return 0;
}
