package commands

import (
	"context"
	"crypto/hkdf"
	"crypto/hpke"
	"crypto/mldsa"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrycrypto"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

// Session approval (WDY-4375). Each registry key is one session; secrets are
// shared only with approved ones. A session gets its approval key only when
// its user asks for it here: until then its registration stays as it was.
// CLI versions that predate the approval fields refuse a registration that
// carries them, and would stop sharing new releases with the session.

func newRegistrySessionCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "session",
		Short: "List and approve the computers and browsers you are signed in on",
	}
	var cloudGRPC string
	cmd.PersistentFlags().StringVar(&cloudGRPC, "cloud-grpc", "", "Cloud gRPC endpoint of the session to use")
	withOp := func(cmd *cobra.Command, run func(context.Context, *registryOp) error) error {
		auth, err := pickAuthEntry(cloudGRPC)
		if err != nil {
			return err
		}
		return withCloud(cmd.Context(), auth, func(ctx context.Context, conn grpc.ClientConnInterface) error {
			op, err := newRegistryOp(ctx, conn, auth)
			if err != nil {
				return err
			}
			return run(ctx, op)
		})
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List your sessions and whether each is approved",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return withOp(cmd, func(ctx context.Context, op *registryOp) error { return op.listSessions(ctx, cmd.OutOrStdout()) })
		},
	}, &cobra.Command{
		Use:   "approve [key-id]",
		Short: "Approve a session so secrets can be shared with it",
		Long: "Without a key id: your first session approves itself; a later one is made ready, and the\n" +
			"command to run on an approved computer is shown. With a key id: approves that session of\n" +
			"yours from this approved computer.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !isInteractiveTerminal() {
				return usageErrorf("Approve a session in a terminal, so you can check which one it is.")
			}
			return withOp(cmd, func(ctx context.Context, op *registryOp) error {
				target := op.keyID
				if len(args) > 0 {
					target = args[0]
				}
				return op.approveSession(ctx, target, cmd.OutOrStdout())
			})
		},
	})
	return cmd
}

// startOver is how a member without a usable approved session begins again.
// Cloud never takes a key from before the member was re-added.
const startOver = "Ask an organization admin to remove and re-add you, then replace the key on each of your computers with: wendy registry key rotate"

// revokedKeyError is Cloud's answer that this computer's key is revoked for
// good, by its owner or because they were removed from the organization.
type revokedKeyError struct{ err error }

func (e *revokedKeyError) Error() string {
	return "Cloud has revoked this computer's registry key, and a revoked key never comes back. Replace it with: wendy registry key rotate\n" +
		"Warning: this computer then no longer opens what was shared with the old key. Approve it again, and ask someone with access to share secrets with it"
}
func (e *revokedKeyError) Unwrap() error { return e.err }

// approvalKey is the session's ML-DSA-65 approval key, derived from its
// registry key: the two live and end together, and an older CLI that rewrites
// the saved session cannot drop one of them (Cloud takes an approval key once).
func approvalKey(priv hpke.PrivateKey) (*mldsa.PrivateKey, error) {
	raw, err := priv.Bytes() // the key's own memory: never clear it
	if err != nil {
		return nil, err
	}
	seed, err := hkdf.Key(sha256.New, raw, nil, "wendy-cli-session-approval-key-v1", mldsa.PrivateKeySize)
	if err != nil {
		return nil, err
	}
	defer clear(seed)
	return mldsa.NewPrivateKey(mldsa.MLDSA65(), seed)
}

// approvableRegistration is the session's registration with its approval key
// and the name the user recognizes it by.
func approvableRegistration(org string, priv hpke.PrivateKey) (*cloudpb.RegisterEncryptionKeyRequest, error) {
	key, err := approvalKey(priv)
	if err != nil {
		return nil, err
	}
	req := registrycrypto.Registration(org, priv.PublicKey())
	req.ApprovalPublicKey = key.PublicKey().Bytes()
	host, _ := os.Hostname()
	if utf8.ValidString(host) {
		for len(host) > registrycrypto.MaxMachineName {
			_, n := utf8.DecodeLastRuneInString(host)
			host = host[:len(host)-n]
		}
		req.MachineName = host
	}
	return req, nil
}

// mySessions reads this user's keys and their verified status.
func (op *registryOp) mySessions(ctx context.Context) (*cloudpb.GetRecipientKeysResponse, []registrycrypto.Recipient, map[string]bool, error) {
	resp, err := cloudpb.NewKeyDirectoryServiceClient(op.conn).GetRecipientKeys(ctx, &cloudpb.GetRecipientKeysRequest{OrganizationId: op.org, Principals: []string{op.me}})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("reading your sessions: %w", err)
	}
	keys, conflicted := registrycrypto.VerifyRecipients(resp, op.roots, op.org)
	keys = slices.DeleteFunc(keys, func(k registrycrypto.Recipient) bool { return k.Principal != op.me })
	return resp, keys, conflicted, nil
}

func (op *registryOp) listSessions(ctx context.Context, out io.Writer) error {
	_, keys, conflicted, err := op.mySessions(ctx)
	if err != nil {
		return err
	}
	for _, k := range keys {
		this := ""
		if k.KeyID == op.keyID {
			this = "  (this computer)"
		}
		_, _ = fmt.Fprintf(out, "%s  %-8s  %s, signed in %s%s\n", k.KeyID, k.Status(conflicted), machineName(k), day(k.RegisteredAt), this)
	}
	if conflicted[op.me] {
		return errors.New("your approved sessions do not agree on one first session, so none can be used. " + startOver)
	}
	return nil
}

func (op *registryOp) approveSession(ctx context.Context, target string, out io.Writer) error {
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(out, format+"\n", args...) }
	resp, keys, conflicted, err := op.mySessions(ctx)
	if err != nil {
		return err
	}
	find := func(id string) *registrycrypto.Recipient {
		i := slices.IndexFunc(keys, func(k registrycrypto.Recipient) bool { return k.KeyID == id })
		if i < 0 {
			return nil
		}
		return &keys[i]
	}
	k := find(target)
	switch {
	case conflicted[op.me]:
		return errors.New("your approved sessions do not agree on one first session. " + startOver)
	case k == nil && target == op.keyID:
		// Never registered, or revoked: registering again tells which.
		if err := bindRegistryKey(ctx, op.conn, op.auth, op.key); err != nil {
			return err
		}
		return errors.New("this computer's key was not registered with Cloud; it is now. Run the command again")
	case k == nil:
		return usageErrorf("%s is not a session of yours. See them with: wendy registry session list", target)
	case k.Approved:
		say("%s is already approved.", machineName(*k))
		return nil
	}

	if target == op.keyID {
		first := len(resp.GetApprovers()) == 0 && !slices.ContainsFunc(keys, func(k registrycrypto.Recipient) bool { return k.Approved })
		ready := hasApprovalKey(resp, op.keyID)
		if first {
			say("This becomes your first approved session. Every later one is approved from it.")
			say("If you sign out here or replace its key before you approve another, your approvals start over. %s", startOver)
		}
		if !ready {
			say("This computer's name is stored with its key, so you recognize it when you approve it.")
			say("Wendy versions from before 21 December 2026 no longer recognize the key after this. Releases published with them are then not shared with this computer.")
		}
		question := "Make this computer ready for approval?"
		if first {
			question = "Approve this computer as your first session?"
		}
		if first || !ready {
			if err := confirmOrYes(false, true, question, nil, errors.New("nothing was changed")); err != nil {
				return err
			}
		}
		if !ready {
			req, err := approvableRegistration(op.org, op.key)
			if err != nil {
				return err
			}
			if err := sendRegistryKey(ctx, op.conn, op.auth, req); err != nil {
				return err
			}
			if resp, _, _, err = op.mySessions(ctx); err != nil {
				return err
			}
		}
		if !first {
			say("Approve this computer from one that is approved, in the dashboard or with:")
			say("     wendy registry session approve %s", op.keyID)
			return nil
		}
	} else {
		if own := find(op.keyID); own == nil || !own.Approved {
			return errors.New("this computer is not approved, so it cannot approve another. Run the command on one that is")
		}
		say("Approve %s, signed in %s, key %s.", machineName(*k), day(k.RegisteredAt), k.KeyID)
		if err := confirmOrYes(false, true, "Is this your own session, and does the key match the one it shows?", nil, errors.New("nothing was approved")); err != nil {
			return err
		}
	}

	key, err := approvalKey(op.key)
	if err != nil {
		return err
	}
	payload, err := registrycrypto.ApproveSession(resp, op.roots, op.org, op.me, op.keyID, target, key)
	if err != nil {
		return err
	}
	var req cloudpb.ApproveSessionRequest
	if err := proto.Unmarshal(payload, &req); err != nil {
		return err
	}
	if err := cloudrequest.Invoke(ctx, op.conn, op.auth, cloudpb.KeyDirectoryService_ApproveSession_FullMethodName, &req, new(cloudpb.ApproveSessionResponse)); err != nil {
		return fmt.Errorf("approving the session: %w", err)
	}
	say("Approved %s. New secrets can be shared with it; share an existing one with: wendy app secret share <app>/<NAME>", tui.StripControl(target))
	return nil
}

// hasApprovalKey reports whether the served registration of keyID carries an
// approval key. It only decides whether to register again; ApproveSession
// verifies the registration.
func hasApprovalKey(resp *cloudpb.GetRecipientKeysResponse, keyID string) bool {
	return slices.ContainsFunc(resp.GetKeys(), func(k *cloudpb.RecipientKey) bool {
		var req cloudpb.RegisterEncryptionKeyRequest
		return proto.Unmarshal(k.GetRegistration().GetPayload(), &req) == nil && registrycrypto.KeyID(req.GetPublicKey()) == keyID && len(req.GetApprovalPublicKey()) > 0
	})
}
