package enrollflow

import (
	"context"
	"errors"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// Attempt belongs to one nearby address. Keep it across reconnects and
// serialize access in the caller. Its zero value is ready for first use.
type Attempt struct {
	Attempted  bool
	Credential *NearbyCredential
	Completed  bool
	Failure    string
	CanResume  bool
	Deadline   time.Time
}

type Result struct {
	Status     *pb.SetupStatusResponse
	Disconnect bool
}
type Call func(context.Context, *pb.BluetoothCommand) (*pb.BluetoothResponse, error)
type Prepare func(context.Context, string, string, string, *pb.SetupStatusResponse, func()) (*NearbyCredential, error)

// Check only reconciles the minted identity against Cloud. It cannot resend
// credentials or start a new attempt.
func (a *Attempt) Check(ctx context.Context, check func(context.Context, *NearbyCredential) (bool, error)) error {
	if a == nil || a.Credential == nil {
		return errors.New("Check your Cloud device list before starting enrollment again")
	}
	a.Expire(time.Now())
	if a.Failure != "" {
		return errors.New(a.Failure)
	}
	checkCtx, checkCancel := context.WithTimeout(ctx, 15*time.Second)
	defer checkCancel()
	ok, err := check(checkCtx, a.Credential)
	if ok {
		a.Completed = true
	}
	return err
}

// Enroll runs on explicit user action. Resume reuses the original credential
// only following an explicit device refusal, never following a lost response.
func (a *Attempt) Enroll(ctx context.Context, lite bool, account, organization, name string, status func(context.Context, bool) (*pb.SetupStatusResponse, error), call Call, prepare Prepare) (Result, error) {
	a.Expire(time.Now())
	resume := a.CanResume && a.Credential != nil && a.Credential.Request != nil && !a.Credential.Lite
	if a.Attempted && !resume {
		return Result{}, errors.New("This enrollment cannot be sent again without recovery")
	}
	state, err := status(ctx, lite)
	if err != nil {
		return Result{Disconnect: true}, err
	}
	result := Result{Status: state}
	if resume {
		if state.GetEnrolled() {
			if state.GetPrincipalUri() == a.Credential.Principal {
				a.Completed = true
				a.Failure = ""
				a.clearRequest()
				return result, nil
			}
			a.clearRequest()
			a.Failure = "The device has a different enrolled identity. Open its organization to check it."
			return result, errors.New(a.Failure)
		}
	} else {
		credential, err := prepare(ctx, account, organization, name, state, func() {
			a.Attempted = true
			a.Deadline = time.Now().Add(2 * time.Minute)
		})
		a.Credential = credential
		if err != nil {
			var rejected *NearbyEnrollmentRejectedError
			if errors.As(err, &rejected) {
				a.Attempted = false
			}
			if a.Attempted && credential == nil {
				a.Failure = "The enrollment result is unknown. Open your organization's devices to recover it."
			}
			return result, err
		}
	}
	if !a.Attempted || a.Credential == nil || a.Credential.Request == nil {
		a.clearRequest()
		return result, errors.New("missing enrollment credential or mint confirmation")
	}
	return a.send(ctx, result, call)
}

func (a *Attempt) clearRequest() {
	if a.Credential != nil && a.Credential.Request != nil {
		clear(a.Credential.Request.LiteConfig)
		a.Credential.Request = nil
	}
	a.CanResume = false
}

func (a *Attempt) Expire(now time.Time) {
	if a.Completed {
		return
	}
	if a.CanResume && a.Credential != nil && now.Sub(a.Credential.RequestedAt) >= 15*time.Minute {
		a.clearRequest()
		a.Failure = "This setup attempt expired. Open your organization's devices to recover it."
	}
	if a.Failure == "" && !a.Deadline.IsZero() && !now.Before(a.Deadline) {
		a.clearRequest()
		a.Failure = "Enrollment could not be confirmed. Open your organization's devices to check this attempt before starting another."
	}
}

func (a *Attempt) send(ctx context.Context, result Result, call Call) (Result, error) {
	a.Failure = ""
	a.CanResume = false
	a.Deadline = time.Now().Add(2 * time.Minute)

	credential := a.Credential
	reply, err := call(ctx, &pb.BluetoothCommand{Command: &pb.BluetoothCommand_SetupEnroll{SetupEnroll: credential.Request}})
	if err != nil {
		// A lost reply is ambiguous. Never replay this write or mint a replacement.
		a.clearRequest()
		result.Disconnect = true
		return result, errors.New("Enrollment reply was lost. Checking its result for up to two minutes")
	}
	if reply.GetError() != nil {
		// A device explicitly reported failure. WendyOS persists its ACME account
		// key, so an explicit continuation uses this exact identity and credential.
		// Lite tokens do not have that contract and must not be replayed.
		if !credential.Lite {
			a.CanResume = true
			a.Failure = "Your device could not finish enrollment. Check its internet connection, then continue setup."
		} else {
			a.clearRequest()
			a.Failure = "Your device declined enrollment. Open your organization's devices to recover this attempt."
		}
		return result, errors.New(a.Failure)
	}
	a.clearRequest()
	enrolled := reply.GetSetupEnroll()
	if enrolled == nil || enrolled.GetPrincipalUri() != credential.Principal || enrolled.GetPending() != credential.Lite {
		a.Failure = "The device returned an unexpected enrollment result. Open your organization's devices to check it."
		return result, errors.New(a.Failure)
	}
	if credential.Lite {
		result.Disconnect = true
	} else {
		a.Completed = true
	}
	return result, nil
}
