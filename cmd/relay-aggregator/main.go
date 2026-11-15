// Command relay-aggregator 是将来的进程入口。
//
// 当前骨架不打开套接字，不读取密钥，不访问现有平台，不转发上游，不扣积分。
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stdout, "relay-aggregator 设计骨架：未监听端口，未实现网关、路由、转发与计费")
}
