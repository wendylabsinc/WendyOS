package serialsession

import (
	"errors"
	"golang.org/x/sys/windows"
)

func absentEndpoint(err error) bool {
	return errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND)
}
