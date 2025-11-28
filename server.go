// server.go
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"

	firecracker "github.com/firecracker-microvm/firecracker-go-sdk"
	"github.com/firecracker-microvm/firecracker-go-sdk/client/models"
	"github.com/google/uuid"
)

const baseDir = "/opt/vms/base"

type VMInfo struct {
	ID         string `json:"id"`
	SocketPath string `json:"socket_path"`
	Status     string `json:"status"`
	IP         string `json:"ip"`
	TapName    string `json:"tap_name"`
}

var (
	activeVMs = make(map[string]*firecracker.Machine)
	vmInfo    = make(map[string]VMInfo)
	mu        sync.Mutex
	nextIdx   = 0 // For tap and subnet numbering
)
func withCORS(next http.Handler) http.Handler {
    return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        // Allow your Bun/Agent domain or * for all
        w.Header().Set("Access-Control-Allow-Origin", "*")
        w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
        w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")

        // Handle preflight
        if r.Method == http.MethodOptions {
            w.WriteHeader(http.StatusNoContent)
            return
        }

        next.ServeHTTP(w, r)
    })
}
func findFile(pattern string) (string, error) {
	matches, err := filepath.Glob(filepath.Join(baseDir, pattern))
	if err != nil {
		return "", err
	}
	if len(matches) == 0 {
		return "", fmt.Errorf("no files found for pattern %s", pattern)
	}
	return matches[len(matches)-1], nil
}

func createTap(index int) (string, string, error) {
	tapName := fmt.Sprintf("tap%d", index)
	hostIP := fmt.Sprintf("172.16.%d.1", index)
	guestIP := fmt.Sprintf("172.16.%d.2", index)

	cmds := [][]string{
		{"ip", "tuntap", "add", tapName, "mode", "tap"},
		{"ip", "addr", "add", fmt.Sprintf("%s/24", hostIP), "dev", tapName},
		{"ip", "link", "set", tapName, "up"},
	}

	for _, args := range cmds {
		cmd := exec.Command("sudo", args...)
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", "", fmt.Errorf("failed %v: %v (%s)", args, err, string(out))
		}
	}

	return tapName, guestIP, nil
}

func deleteTap(tapName string) {
	_ = exec.Command("sudo", "ip", "link", "del", tapName).Run()
}

func startVMHandler(w http.ResponseWriter, r *http.Request) {
	ctx := context.Background()

	kernelPath, err := findFile("vmlinux*")
	if err != nil {
		http.Error(w, fmt.Sprintf("kernel not found: %v", err), 500)
		return
	}
	rootfsPath, err := findFile("*.ext4")
	if err != nil {
		http.Error(w, fmt.Sprintf("rootfs not found: %v", err), 500)
		return
	}

	mu.Lock()
	index := nextIdx
	nextIdx++
	mu.Unlock()

	vmID := uuid.New().String()
	socketPath := fmt.Sprintf("/tmp/firecracker-%s.sock", vmID)
	_ = os.Remove(socketPath)

	tapName, guestIP, err := createTap(index)
	if err != nil {
		http.Error(w, fmt.Sprintf("failed to create TAP: %v", err), 500)
		return
	}

	stdoutPath := fmt.Sprintf("/tmp/firecracker-%s-stdout.log", vmID)
	stderrPath := fmt.Sprintf("/tmp/firecracker-%s-stderr.log", vmID)
	stdout, _ := os.OpenFile(stdoutPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	stderr, _ := os.OpenFile(stderrPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)

	cfg := firecracker.Config{
		SocketPath:      socketPath,
		KernelImagePath: kernelPath,
		KernelArgs: fmt.Sprintf(
			"console=ttyS0 reboot=k panic=1 pci=off ip=%s::172.16.%d.1:255.255.255.0::eth0:off",
			guestIP, index,
		),
		Drives: []models.Drive{
			{
				DriveID:      firecracker.String("rootfs"),
				PathOnHost:   firecracker.String(rootfsPath),
				IsRootDevice: firecracker.Bool(true),
				IsReadOnly:   firecracker.Bool(false),
			},
		},
		MachineCfg: models.MachineConfiguration{
			VcpuCount:  firecracker.Int64(1),
			MemSizeMib: firecracker.Int64(512),
			Smt:        firecracker.Bool(false),
		},
		NetworkInterfaces: firecracker.NetworkInterfaces{
			{
				StaticConfiguration: &firecracker.StaticNetworkConfiguration{
					HostDevName: tapName,
					MacAddress:  fmt.Sprintf("AA:FC:00:00:%02X:%02X", index, 1),
				},
			},
		},
	}

	cmd := firecracker.VMCommandBuilder{}.
		WithBin("firecracker").
		WithSocketPath(socketPath).
		WithStdout(stdout).
		WithStderr(stderr).
		Build(ctx)

	machine, err := firecracker.NewMachine(ctx, cfg, firecracker.WithProcessRunner(cmd))
	if err != nil {
		deleteTap(tapName)
		http.Error(w, fmt.Sprintf("failed creating machine: %v", err), 500)
		return
	}

	go func() {
		if err := machine.Start(ctx); err != nil {
			log.Printf("failed to start VM %s: %v", vmID, err)
			deleteTap(tapName)
			return
		}
		log.Printf("VM %s started successfully on %s (guest %s)", vmID, tapName, guestIP)
	}()

	mu.Lock()
	activeVMs[vmID] = machine
	vmInfo[vmID] = VMInfo{ID: vmID, SocketPath: socketPath, Status: "running", IP: guestIP, TapName: tapName}
	mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(vmInfo[vmID])
}

func execCommandHandler(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" {
		http.Error(w, "missing ?id=", 400)
		return
	}

	cmdBytes, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "failed to read body", 400)
		return
	}
	command := string(cmdBytes)

	mu.Lock()
	info, ok := vmInfo[id]
	mu.Unlock()

	if !ok || info.Status != "running" {
		http.Error(w, "vm not running", 400)
		return
	}

	keyPath := "/opt/vms/base/ubuntu-24.04.id_rsa"
	sshCmd := exec.Command(
		"ssh",
		"-i", keyPath,
		"-o", "StrictHostKeyChecking=no",
		fmt.Sprintf("root@%s", info.IP),
		command,
	)
	output, err := sshCmd.CombinedOutput()
	if err != nil {
		http.Error(w, fmt.Sprintf("command failed: %v\n%s", err, string(output)), 500)
		return
	}

	w.Header().Set("Content-Type", "text/plain")
	w.Write(output)
}

func stopVMHandler(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" {
		http.Error(w, "missing ?id=", 400)
		return
	}

	mu.Lock()
	machine, ok := activeVMs[id]
	info := vmInfo[id]
	mu.Unlock()

	if !ok {
		http.Error(w, "vm not found", 404)
		return
	}

	if err := machine.StopVMM(); err != nil {
		http.Error(w, fmt.Sprintf("failed to stop: %v", err), 500)
		return
	}

	deleteTap(info.TapName)

	mu.Lock()
	delete(activeVMs, id)
	info.Status = "stopped"
	vmInfo[id] = info
	mu.Unlock()

	log.Printf("VM %s stopped, tap %s deleted", id, info.TapName)
	w.Write([]byte(fmt.Sprintf("VM %s stopped", id)))
}

func listVMsHandler(w http.ResponseWriter, r *http.Request) {
	mu.Lock()
	defer mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(vmInfo)
}

func main() {
	mux := http.NewServeMux()
	
	mux.HandleFunc("/vm/start", startVMHandler)
	mux.HandleFunc("/vm/stop", stopVMHandler)
	mux.HandleFunc("/vm/list", listVMsHandler)
	mux.HandleFunc("/vm/exec", execCommandHandler)
	handler:= withCORS(mux)
	log.Println("Firecracker VM server listening on :8080 ...")
	if err := http.ListenAndServe(":8080", handler); err != nil {
		log.Fatalf("server failed: %v", err)
	}
}

