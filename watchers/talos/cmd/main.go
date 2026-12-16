package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/DRuggeri/labwatch/talosinitializer"
	"github.com/DRuggeri/labwatch/watchers/talos"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	initializer, err := talosinitializer.NewTalosInitializer("/home/boss/talos/scenarios/configs.yaml", "/home/boss/talos/scenarios", "", log)
	if err != nil {
		panic(err)
	}
	names, err := initializer.GetTalosNodeNames("virtual-2")
	if err != nil {
		panic(err)
	}
	w, err := talos.NewTalosWatcher(context.Background(), "/home/boss/talos/scenarios/virtual-2/talosconfig", "virtual-2", names, log)
	if err != nil {
		panic(err)
	}

	info := make(chan map[string]talos.NodeStatus)
	go w.Watch(context.Background(), info)
	for {
		status := <-info
		fmt.Println(time.Now().String())
		//fmt.Println("Node\t\tConn\tapid\tkubelt\tcontainerd\tAddrs")
		fmt.Println("Node\t\tConn\t\tStage\t\tInstalled\t\tReady\t\tAddrs")

		nodes := []string{}
		for node := range status {
			nodes = append(nodes, node)
		}
		sort.Strings(nodes)

		for _, node := range nodes {
			nodeStatus := status[node]
			//fmt.Printf("%s\t%s\t%s\t%s\t%s\t%s\n", nodeStatus.Node, nodeStatus.WatcherState, nodeStatus.Services["apid"].Healthy, nodeStatus.Services["kubelet"].Healthy, nodeStatus.Services["containerd"].Healthy, strings.Join(nodeStatus.Addresses, ","))
			fmt.Printf("%s\t%s\t%s\t%t\t%t\t%s\n", nodeStatus.Node, nodeStatus.WatcherState, nodeStatus.Stage, nodeStatus.Installed, nodeStatus.Ready, strings.Join(nodeStatus.Addresses, ","))
		}
		fmt.Println()
	}
}
