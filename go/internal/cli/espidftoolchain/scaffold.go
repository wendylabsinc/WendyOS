package espidftoolchain

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// ScaffoldNativeProject creates a Wendy Lite ESP-IDF starter without invoking
// ESP-IDF. The app ID has already been validated by the caller. The manifest
// is written with the starter so a failed scaffold can be retried.
func ScaffoldNativeProject(dir, appID string, manifest []byte) (err error) {
	mainDir := filepath.Join(dir, "main")
	files := []struct {
		path    string
		content string
	}{
		{"CMakeLists.txt", fmt.Sprintf(`cmake_minimum_required(VERSION 3.16)
# Wendy Core pulls in WAMR, which declares CMake 3.5 compatibility.
set(CMAKE_POLICY_VERSION_MINIMUM 3.5)
%s
include($ENV{IDF_PATH}/tools/cmake/project.cmake)
project(%s)
`, SdkconfigDefaultsLine, appID)},
		{"sdkconfig.defaults", appDefaultsContent},
		{filepath.Join("main", "CMakeLists.txt"), "idf_component_register(SRCS \"main.c\" INCLUDE_DIRS \".\" REQUIRES wendy_core)\n"},
		{filepath.Join("main", "idf_component.yml"), fmt.Sprintf(`dependencies:
  wendy_core:
    git: %q
    path: components/wendy_core
`, WendyLiteGitURL)},
		{filepath.Join("main", "main.c"), `#include <stdio.h>

#include "esp_err.h"
#include "wendy_core.h"

void app_main(void)
{
    ESP_ERROR_CHECK(wendy_core_init());
    puts("Hello from Wendy Lite!");
}
`},
		{"wendy.json", string(manifest)},
	}

	for _, name := range []string{"main", "CMakeLists.txt", "sdkconfig", "sdkconfig.defaults", "sdkconfig.defaults.wendy", "wendy.json"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			return fmt.Errorf("%s already exists in %s", name, dir)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if err := os.Mkdir(mainDir, 0o755); err != nil {
		return err
	}
	created := []string{mainDir}
	defer func() {
		if err != nil {
			for i := len(created) - 1; i >= 0; i-- {
				if cleanupErr := os.Remove(created[i]); cleanupErr != nil && !errors.Is(cleanupErr, fs.ErrNotExist) {
					err = errors.Join(err, cleanupErr)
				}
			}
		}
	}()
	for _, file := range files {
		path := filepath.Join(dir, file.path)
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return err
		}
		created = append(created, path)
		_, writeErr := f.WriteString(file.content)
		if err := errors.Join(writeErr, f.Close()); err != nil {
			return fmt.Errorf("writing %s: %w", path, err)
		}
	}
	return nil
}
