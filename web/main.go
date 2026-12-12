package main

import (
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/web/taskview"
)

func main() {
	port := flag.Int("port", 0, "HTTP 端口，0 表示自动选择")
	task := flag.String("task", "", "Swarx 任务 ID，默认取 SWARX_TASK_ID")
	snapshotPath := flag.String("snapshot", "", "本地任务快照 JSON 文件")
	flag.Parse()

	if os.Getenv(client.EnvWorkerToken) != "" {
		log.Fatal("请从有权限读取本地任务的前台会话启动看板")
	}
	var taskSet, snapshotSet bool
	flag.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "task":
			taskSet = true
		case "snapshot":
			snapshotSet = true
		}
	})
	if taskSet && snapshotSet {
		log.Fatal("请在 -task 和 -snapshot 中选择一项")
	}

	var snapshot []byte
	taskID := strings.TrimSpace(*task)
	if snapshotSet {
		if *snapshotPath == "" {
			log.Fatal("请为 -snapshot 指定 JSON 文件")
		}
		var err error
		snapshot, err = os.ReadFile(*snapshotPath)
		if err != nil {
			log.Fatalf("无法读取本地任务快照: %v", err)
		}
	} else {
		if taskID == "" {
			taskID = strings.TrimSpace(os.Getenv("SWARX_TASK_ID"))
		}
		if taskID == "" {
			log.Fatal("缺少当前任务 ID。请指定 -task、设置 SWARX_TASK_ID，或使用 -snapshot 打开本地快照")
		}
		if taskID == "." || taskID == ".." || strings.Contains(taskID, "/") {
			log.Fatal("任务 ID 必须是一个独立的标识符")
		}
	}

	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(*port)))
	if err != nil {
		log.Fatal(err)
	}
	host := listener.Addr().String()
	var handler http.Handler
	if snapshotSet {
		handler, err = taskview.NewSnapshotHandler(host, snapshot)
		if err != nil {
			log.Fatal(err)
		}
	} else {
		handler = taskview.NewHandler(host, taskID, client.New(client.Options{DisableAutoStart: true}))
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	fmt.Printf("http://%s\n", host)
	log.Fatal(server.Serve(listener))
}
