package enrollmentproxy

import (
	"strings"
	"testing"

	"golang.org/x/crypto/acme"
)

func TestCheckDirectoryChecksEachEnrollmentAuthority(t *testing.T) {
	const directory = "https://pki.example/11111111-1111-4111-8111-111111111111/acme/directory"
	valid := acme.Directory{NonceURL: "https://PKI.example:443/nonce", RegURL: "https://pki.example/register", OrderURL: "https://pki.example/order"}
	if err := CheckDirectory(directory, valid); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"newNonce", "newAccount", "newOrder"} {
		for _, value := range []string{"", "/relative", "http://pki.example/op", "https://pki.example:8443/op", "https://canonical.example/op"} {
			d := valid
			switch field {
			case "newNonce":
				d.NonceURL = value
			case "newAccount":
				d.RegURL = value
			case "newOrder":
				d.OrderURL = value
			}
			if err := CheckDirectory(directory, d); err == nil || !strings.Contains(err.Error(), field) {
				t.Errorf("%s %q returned %v", field, value, err)
			}
		}
	}
}
