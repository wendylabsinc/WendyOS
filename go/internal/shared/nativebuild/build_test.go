package nativebuild

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
)

// currentFiles simulates an agent already holding the requested manifest.
// The host still has to complete the bidirectional stream.
type currentFiles struct {
	agentpb.WendyFileSyncServiceClient
	agentpb.WendyFileSyncService_SyncFilesClient
	start                    *agentpb.FileSyncStart
	opened, closed, complete bool
}

func (f *currentFiles) SyncFiles(context.Context, ...grpc.CallOption) (agentpb.WendyFileSyncService_SyncFilesClient, error) {
	f.opened = true
	return f, nil
}
func (f *currentFiles) Send(req *agentpb.FileSyncRequest) error {
	if f.start != nil || req.GetStart() == nil {
		return errors.New("unexpected transfer")
	}
	f.start = req.GetStart()
	return nil
}
func (f *currentFiles) CloseSend() error { f.closed = true; return nil }
func (f *currentFiles) Recv() (*agentpb.FileSyncResponse, error) {
	if f.closed {
		f.complete = true
		return &agentpb.FileSyncResponse{ResponseType: &agentpb.FileSyncResponse_Complete{Complete: &agentpb.FileSyncComplete{}}}, nil
	}
	return &agentpb.FileSyncResponse{ResponseType: &agentpb.FileSyncResponse_Manifest{Manifest: f.start.GetManifest()}}, nil
}

func TestPrepareNativeProject(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses executable permissions and shell fixtures")
	}
	for _, kind := range []string{"native-process", "swift", "xcode"} {
		t.Run(kind, func(t *testing.T) {
			if kind != "native-process" && runtime.GOOS != "darwin" {
				t.Skip("macOS toolchain target")
			}
			dir := t.TempDir()
			write := func(file, data string, mode os.FileMode) {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(data), mode); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("APP_MODE", "dev")
			cfg := &appconfig.AppConfig{AppID: "sh.wendy.Test", RestartPolicy: "on-failure", Run: &appconfig.RunConfig{Args: []string{"hello world"}, Cwd: "."}, Env: map[string]string{"MODE": "$APP_MODE"}}
			command := "App"
			switch kind {
			case "native-process":
				cfg.Run.Command = command
				write(command, "#!/bin/sh\n", 0755)
				write("Dockerfile", "FROM scratch", 0644)
			case "swift":
				cfg.Platform = "darwin"
				write("Package.swift", "", 0644)
				write("swift", `#!/bin/sh
set -eu
case "$*" in
 "package dump-package") echo '{"products":[{"name":"App","type":{"executable":null}}]}';;
 "build -c release") mkdir -p .build/release; echo binary > .build/release/App; chmod +x .build/release/App;;
 "build -c release --show-bin-path") echo "$PWD/.build/release";;
 *) exit 1;;
esac
`, 0755)
			case "xcode":
				cfg.Platform = "darwin"
				if err := os.Mkdir(filepath.Join(dir, "App.xcodeproj"), 0755); err != nil {
					t.Fatal(err)
				}
				write("xcodebuild", `#!/bin/sh
set -eu
if [ "$1" = "-list" ]; then
 echo '{"project":{"schemes":["App"]}}'
else
 dir=.xcode/Build/Products/Release/App.app/Contents/MacOS
 mkdir -p "$dir"
 echo binary > "$dir/App"
 chmod +x "$dir/App"
fi
`, 0755)
				command = "App.app/Contents/MacOS/App"
			}
			data, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			write("wendy.json", string(data), 0644)
			write("Brewfile.wendy", "", 0644)
			files := new(currentFiles)
			conn := &grpcclient.AgentConnection{FileSyncService: files}
			conn.CacheAgentVersion(&agentpb.GetAgentVersionResponse{Os: "darwin", CpuArchitecture: runtime.GOARCH, Featureset: []string{"native-process"}})
			if kind == "native-process" {
				conn.NoSavedIdentity = true
				_, err := Prepare(t.Context(), conn, cfg, deploy.Request{ProjectPath: dir})
				if err == nil || !strings.Contains(err.Error(), "authenticated") || files.opened {
					t.Fatalf("unverified connection: error=%v sync opened=%v", err, files.opened)
				}
				conn.NoSavedIdentity = false
			}
			var progress bytes.Buffer
			create, err := Prepare(t.Context(), conn, cfg, deploy.Request{ProjectPath: dir, Progress: &progress})
			if err != nil {
				t.Fatal(err)
			}
			if create.GetCmd() != command || create.GetAppName() != cfg.AppID || create.GetWorkingDir() != "." || !slices.Equal(create.GetUserArgs(), cfg.Run.Args) || !slices.Equal(create.GetEnv(), []string{"MODE=dev"}) || create.GetRestartPolicy().GetMode() != agentpb.RestartPolicyMode_ON_FAILURE {
				t.Fatal("wrong native creation request")
			}
			var sent appconfig.AppConfig
			if err := json.Unmarshal(create.AppConfig, &sent); err != nil {
				t.Fatal(err)
			}
			if sent.Platform != "darwin" || sent.Brewfile != "Brewfile.wendy" || cfg.Brewfile != "" || (kind == "native-process" && cfg.Platform != "") {
				t.Fatal("implicit project settings must apply only to the request")
			}
			var paths []string
			for _, entry := range files.start.GetManifest().GetFiles() {
				paths = append(paths, entry.GetPath())
			}
			if files.start.GetAppId() != cfg.AppID || !files.complete || !slices.Contains(paths, command) || !slices.Contains(paths, "Brewfile.wendy") || !strings.Contains(progress.String(), "Files up to date.") {
				t.Fatalf("sync failed %v, progress %q", paths, progress.String())
			}
		})
	}
}

func TestPrepareValidatesTargetAndCancellationBeforeSync(t *testing.T) {
	cfg := &appconfig.AppConfig{AppID: "sh.wendy.Test", Run: &appconfig.RunConfig{Command: "/usr/bin/true"}}
	conn := &grpcclient.AgentConnection{}
	req := deploy.Request{ProjectPath: t.TempDir()}
	conn.CacheAgentVersion(&agentpb.GetAgentVersionResponse{Os: "linux"})
	if _, err := Prepare(t.Context(), conn, cfg, req); !errors.Is(err, ErrTargetMismatch) {
		t.Fatalf("wrong target: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Prepare(ctx, conn, cfg, req); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
}

func TestProductNameStaysInBuildDirectory(t *testing.T) {
	for _, name := range []string{"", "..", "../other", "/tmp/other", "a/b", "a\\b"} {
		if err := checkProductName(name); err == nil {
			t.Errorf("accepted %q", name)
		}
	}
}
