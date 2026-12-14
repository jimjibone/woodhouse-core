// fakeagent stands in for woodhouse-agent in the VM webui stage: it serves
// local.AgentService on a unix socket, accepts every client firewall rule
// except ports below 1024 (which it refuses, as the real agent refuses OS
// ports), and writes each set it receives to a file, one JSON line per call.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"log"
	"net"
	"os"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	localapi "github.com/jimjibone/woodhouse-api/go/v2/local"
	"google.golang.org/grpc"
)

type server struct {
	localapi.UnimplementedAgentServiceServer
	log *os.File
}

func (s *server) SetClientFirewallRules(_ context.Context, req *clientsapi.SetClientFirewallRulesRequest) (*clientsapi.SetClientFirewallRulesResponse, error) {
	resp := &clientsapi.SetClientFirewallRulesResponse{}
	var rules []map[string]any
	for _, r := range req.GetRules() {
		rules = append(rules, map[string]any{"client_id": r.GetClientId(), "protocol": r.GetProtocol(), "port": r.GetPort()})
		if r.GetPort() < 1024 {
			resp.Refused = append(resp.Refused, &clientsapi.RefusedFirewallRule{Rule: r, Reason: "port is used by the operating system"})
		}
	}
	b, _ := json.Marshal(map[string]any{"rules": rules})
	s.log.Write(append(b, '\n'))
	return resp, nil
}

func main() {
	sock := flag.String("socket", "agent.sock", "unix socket to serve")
	logPath := flag.String("log", "fakeagent.log", "file the received sets are appended to")
	flag.Parse()
	os.Remove(*sock)
	lis, err := net.Listen("unix", *sock)
	if err != nil {
		log.Fatal(err)
	}
	f, err := os.OpenFile(*logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		log.Fatal(err)
	}
	srv := grpc.NewServer()
	localapi.RegisterAgentServiceServer(srv, &server{log: f})
	log.Fatal(srv.Serve(lis))
}
