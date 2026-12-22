//go:build ios && cgo

package profilevault

/*
#cgo LDFLAGS: -framework CoreFoundation -framework Security
#include <CoreFoundation/CoreFoundation.h>
#include <Security/Security.h>
#include <string.h>

// The host and VPN extension have different default keychain access groups.
// Both explicitly address the same entitled App Group. Never fall back to the
// caller's private group, including when provisioning is misconfigured.
static OSStatus profileKey(uint8_t *output, bool create) {
    CFBundleRef bundle = CFBundleGetMainBundle();
    if (!bundle) return errSecMissingEntitlement;
    CFTypeRef group = CFBundleGetValueForInfoDictionaryKey(bundle, CFSTR("WendyProfileAccessGroup"));
    if (!group || CFGetTypeID(group) != CFStringGetTypeID() || !CFStringHasPrefix(group, CFSTR("group."))) {
        return errSecMissingEntitlement;
    }
    const void *keys[] = {
        kSecClass, kSecAttrService, kSecAttrAccount, kSecAttrAccessGroup,
        kSecAttrSynchronizable, kSecAttrAccessible, kSecReturnData
    };
    const void *values[] = {
        kSecClassGenericPassword, CFSTR("dev.wendy.profile"), CFSTR("aes-256-v1"), group,
        kCFBooleanFalse, kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly, kCFBooleanTrue
    };
    CFDictionaryRef query = CFDictionaryCreate(NULL, keys, values, 7,
        &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
    CFTypeRef result = NULL;
    OSStatus status = SecItemCopyMatching(query, &result);
    if (create && status == errSecItemNotFound) {
        uint8_t bytes[32];
        status = SecRandomCopyBytes(kSecRandomDefault, sizeof(bytes), bytes);
        if (status == errSecSuccess) {
            CFDataRef data = CFDataCreate(NULL, bytes, sizeof(bytes));
            memset_s(bytes, sizeof(bytes), 0, sizeof(bytes));
            CFMutableDictionaryRef item = CFDictionaryCreateMutableCopy(NULL, 0, query);
            CFDictionaryRemoveValue(item, kSecReturnData);
            CFDictionarySetValue(item, kSecValueData, data);
            status = SecItemAdd(item, NULL);
            CFRelease(item);
            CFRelease(data);
            // Concurrent first launch of the app and extension must converge
            // on the winning item. Neither process ever updates an existing key.
            if (status == errSecSuccess || status == errSecDuplicateItem) {
                status = SecItemCopyMatching(query, &result);
            }
        }
    }
    CFRelease(query);
    if (status == errSecSuccess) {
        if (!result || CFGetTypeID(result) != CFDataGetTypeID() || CFDataGetLength(result) != 32) {
            status = errSecDecode;
        } else {
            CFDataGetBytes(result, CFRangeMake(0, 32), output);
        }
    }
    if (result) CFRelease(result);
    return status;
}
*/
import "C"

import (
	"crypto/aes"
	"crypto/cipher"
	"fmt"
)

// Read through Keychain for every operation. The VPN can run in the
// background after the first unlock, without prompting for user presence.
func profileCipher(create bool) (cipher.AEAD, error) {
	var key [32]byte
	defer clear(key[:])
	if status := C.profileKey((*C.uint8_t)(&key[0]), C.bool(create)); status != C.errSecSuccess {
		return nil, fmt.Errorf("profile key unavailable in iOS Keychain (status %d)", status)
	}
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func platformSeal(purpose string, data []byte) ([]byte, error) {
	aead, err := profileCipher(true)
	if err != nil {
		return nil, err
	}
	return aead.Seal(nil, nil, data, []byte(purpose)), nil
}

func platformOpen(purpose string, data []byte) ([]byte, error) {
	aead, err := profileCipher(false)
	if err != nil {
		return nil, err
	}
	return aead.Open(nil, nil, data, []byte(purpose))
}
