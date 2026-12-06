cmake_minimum_required(VERSION 3.16)
set(CMAKE_POLICY_VERSION_MINIMUM 3.5)

# Use the same Wendy components and board profile as the emulated firmware.
set(wendy_source "$ENV{WENDY_LITE_SOURCE}")
if(NOT wendy_source AND EXISTS "$ENV{WENDY_SIM_LITE_FIRMWARE}/source/components/wendy_core")
    set(wendy_source "$ENV{WENDY_SIM_LITE_FIRMWARE}/source")
endif()
if(NOT wendy_source)
    # The manifest also accepts a binary-only boot image.
    include(FetchContent)
    FetchContent_Declare(wendy_lite
        URL https://codeload.github.com/wendylabsinc/wendy-lite/tar.gz/6b8bc11b0ee5c48c7777136de2ccc684dbec4325
        URL_HASH SHA256=296d589048742229ee4a9a2add0ce9ef3c11c291d17f2b95d5847eaacdf9f49b
        SOURCE_SUBDIR components)
    FetchContent_MakeAvailable(wendy_lite)
    set(wendy_source "${wendy_lite_SOURCE_DIR}")
endif()
set(board "${wendy_source}/boards/seeed_xiao_esp32s3_native.defaults")
if(NOT EXISTS "${board}")
    message(FATAL_ERROR "Set WENDY_LITE_SOURCE to the Wendy Lite firmware source tree with the XIAO ESP32-S3 native board profile.")
endif()
set(EXTRA_COMPONENT_DIRS "${wendy_source}/components")
set(SDKCONFIG_DEFAULTS "${wendy_source}/sdkconfig.defaults;${board};sdkconfig.defaults")

include($ENV{IDF_PATH}/tools/cmake/project.cmake)
idf_build_set_property(MINIMAL_BUILD ON)
project(scene_camera)

# The UART management driver includes the target's HAL headers on ESP-IDF 6.
idf_component_get_property(usj_lib wendy_usj COMPONENT_LIB)
target_include_directories(${usj_lib} PRIVATE
    "$ENV{IDF_PATH}/components/esp_hal_uart/include"
    "$ENV{IDF_PATH}/components/esp_hal_uart/esp32s3/include")
include("${wendy_source}/cmake/dependency_patches.cmake")
wendy_patch_nimble()
