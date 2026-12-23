// schema emits the actual Agent recording descriptor for the Python app.
// It consumes the repository's generated protocol, not a second wire definition.
package main

import (
	"log"
	"os"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/recordingpb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
)

func main() {
	b, err := proto.Marshal(protodesc.ToFileDescriptorProto(pb.File_wendy_agent_apps_v1_recording_proto))
	if err != nil {
		log.Fatal(err)
	}
	if _, err := os.Stdout.Write(b); err != nil {
		log.Fatal(err)
	}
}
