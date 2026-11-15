# relay-aggregator

Kamer 的 AI API 中转聚合层。范围是纯转发和智能路由。用户、API Key、充值和积分主账留在现有平台。

**设计状态：设计文档 + 可编译骨架。业务未实现。**

进程不监听端口，不转发，不鉴权，不扣费。仓库里没有健康检查端点。`go build` 通过只说明入口能编译，不能说明 OpenAI 兼容 API 已经可用，也不能说明已经对接 Kamer 平台。

默认分支仅含初始 README，提交 `b41ed88fff60e97666c8882e8740356ed11043ec`。本设计在独立分支，通过 draft PR 评审。合并不在本次范围内。

## 阅读顺序

1. [用户需求转录](docs/requirements/original-v0.1.md)：转交正文。架构图已文字化，澄清不在其中。
2. [PRD](docs/PRD.md)：原始要求与设计澄清分开。
3. [架构](docs/architecture.md)、[模块](docs/modules.md)、[平台契约](docs/integration-contract.md)、[计费状态机](docs/billing-state-machine.md)、[路由](docs/routing.md)。
4. [技术选型](docs/tech-choices.md)、[安全](docs/security.md)、[可观测](docs/observability.md)、[阶段验收](docs/phases.md)。
5. [待确认](docs/open-questions.md)：未知接口不挡住本提案，但挡住生产声明。

文档之间使用相对链接。

## 目录

```text
.
├── cmd/relay-aggregator/                 最小入口：打印说明并退出
│   ├── README.md
│   └── main.go
├── configs/aggregator.example.yaml       占位示例，进程不加载
├── docs/
│   ├── PRD.md
│   ├── architecture.md
│   ├── billing-state-machine.md
│   ├── integration-contract.md
│   ├── modules.md
│   ├── observability.md
│   ├── open-questions.md
│   ├── phases.md
│   ├── requirements/original-v0.1.md
│   ├── routing.md
│   ├── security.md
│   └── tech-choices.md
├── internal/
│   ├── README.md
│   ├── billing/          README.md + doc.go
│   ├── config/           README.md + doc.go
│   ├── gateway/          README.md + doc.go
│   ├── observability/    README.md + doc.go
│   ├── router/           README.md + doc.go
│   ├── upstream/         README.md + doc.go
│   └── usage/            README.md + doc.go
├── .gitignore
├── go.mod
└── README.md
```

`internal` 各包的 `doc.go` 只有包注释，没有路由、转发或计费函数。模块是并列包，Router 不放在 Gateway 目录里面，避免依赖方向被目录层级写反。说明见 [internal/README.md](internal/README.md)。

## 本地检查

在仓库根目录：

```bash
go build -o /tmp/relay-aggregator ./cmd/relay-aggregator
go vet ./...
gofmt -l .
```

`gofmt -l` 无输出表示 Go 源文件已格式化。需要本机有 Go 1.22 或兼容版本。模块没有第三方依赖。

## 交接时不要做的事

- 不要建用户表、密码、OAuth、充值单或积分主账。Billing Adapter 只保存平台给出的 `subject_ref`，以及本地请求和结算状态。
- 不要在平台契约确认前把 [integration-contract.md](docs/integration-contract.md) 里的路径当成已对接 API。
- 不要提交真实密钥。示例主机以 `.example.invalid` 结尾，密钥只出现 `secret://placeholder/...`。
- 不要把对话正文写入日志、指标、追踪或数据库。
- 实现代码时遵守 [modules.md](docs/modules.md) 的依赖方向。从 [phases.md](docs/phases.md) 的 Phase 1 模拟验收做起。

## 明确不包含

真实上游调用、真实扣费、真实支付、管理后台、流式响应、价格抓取、生产可用性声明。
