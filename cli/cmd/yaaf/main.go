package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/kimayatech/yaaf/spec"
)

// version is set at build time: -ldflags "-X main.version=v0.2.0".
var version = "dev"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(1)
	}
	switch os.Args[1] {
	case "version":
		fmt.Println("yaaf " + version)
	case "validate":
		if len(os.Args) < 3 {
			fmt.Fprintln(os.Stderr, "usage: yaaf validate <agent-spec.json>")
			os.Exit(1)
		}
		data, err := os.ReadFile(os.Args[2])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		var a spec.AgentSpec
		if err := json.Unmarshal(data, &a); err != nil {
			fmt.Fprintln(os.Stderr, "invalid spec JSON:", err)
			os.Exit(1)
		}
		if err := a.Validate(); err != nil {
			fmt.Fprintln(os.Stderr, "spec validation failed:", err)
			os.Exit(1)
		}
		fmt.Printf("valid agent spec: %s (harness=%s, model=%s)\n", a.Metadata.Name, a.Runtime.Harness, a.Runtime.Model)
	case "dev":
		if err := runDev(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "yaaf dev:", err)
			os.Exit(1)
		}
	case "login", "logout", "cluster", "init", "push", "promote", "agents", "chat", "logs", "eval", "apply":
		cmds := map[string]func([]string) error{
			"init": runInit, "push": runPush, "promote": runPromote,
			"agents": runAgents, "chat": runChat, "logs": runLogs, "eval": runEval, "apply": runApply,
			"login": runLogin, "logout": runLogout, "cluster": runCluster,
		}
		if err := cmds[os.Args[1]](os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "yaaf %s: %v\n", os.Args[1], err)
			os.Exit(1)
		}
	case "help", "-h", "--help":
		usage()
	default:
		usage()
		os.Exit(1)
	}
}

func usage() {
	fmt.Println("yaaf — run agents on native harnesses behind one API")
	fmt.Println()
	fmt.Println("Local:")
	fmt.Println("  yaaf dev                        Start a local control plane and Studio")
	fmt.Println("  yaaf init [name] [-harness h]   Write a starter agent.json")
	fmt.Println("  yaaf validate <file>            Validate an agent spec")
	fmt.Println()
	fmt.Println("Connect to a control plane:")
	fmt.Println("  yaaf login [url]                Save the address and an API key (default https://app.yaaf.ai)")
	fmt.Println("  yaaf logout                     Forget them")
	fmt.Println("  YAAF_URL and YAAF_API_KEY       Used instead of the saved ones when set")
	fmt.Println()
	fmt.Println("Against that control plane (http://127.0.0.1:8080 if there is none):")
	fmt.Println("  yaaf push <file>                Create the agent, or publish a new version to dev")
	fmt.Println("  yaaf promote <agentId>          Point prod at the dev version (-version N, -env)")
	fmt.Println("  yaaf agents                     List agents and their environments")
	fmt.Println("  yaaf chat <agentId> [message]   Chat, streaming replies (-env prod, -thread id)")
	fmt.Println("  yaaf logs [agentId]             Recent runs (-n 20, -status failed)")
	fmt.Println("  yaaf eval <agentId> <cases.json> Compare versions, harnesses or models on a test set")
	fmt.Println("  yaaf apply <bundle>             Create or update the agents, tool servers and schedules of a bundle (-dry-run, -answer k=v)")
	fmt.Println()
	fmt.Println("Run agents in your own cloud:")
	fmt.Println("  yaaf cluster create <name>      Register a cluster and show how to install it (-apply runs Helm)")
	fmt.Println("  yaaf cluster list")
	fmt.Println("  yaaf cluster status <id>        Status, version and model keys (-wait until it is online)")
	fmt.Println("  yaaf cluster upgrade <id>       Move it to the control plane's version (-apply runs Helm)")
	fmt.Println("  yaaf cluster delete <id>        Disconnect it and revoke its token")
	fmt.Println()
	fmt.Println("  yaaf version                    Print the CLI version")
}
