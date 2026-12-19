// leak starts a container, a network and a volume and ends without removing
// them, as a test that crashes would. Ryuk removes them some seconds later.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
)

func main() {
	ctx := context.Background()
	nw, err := network.New(ctx)
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	c, err := testcontainers.Run(ctx, "redis:alpine",
		network.WithNetwork([]string{"cache"}, nw),
		testcontainers.WithMounts(testcontainers.ContainerMount{
			Source: testcontainers.GenericVolumeMountSource{Name: "leak-data"}, Target: "/data",
		}),
		testcontainers.WithWaitStrategy(wait.ForLog("Ready to accept connections")),
	)
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	fmt.Println("left", c.GetContainerID()[:12], nw.Name)
}
