#include <stdio.h>

#include "esp_err.h"
#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#include "wendy_core.h"
#include "wendy_pki_crypto.h"
#include "wendy_sensor_link.h"

void app_main(void)
{
    ESP_ERROR_CHECK(wendy_pki_memory_init() ? ESP_FAIL : ESP_OK);
    ESP_ERROR_CHECK(wendy_pki_crypto_init() ? ESP_FAIL : ESP_OK);
    ESP_ERROR_CHECK(wendy_sensor_link_init());
    // Device management and SensorLink share the simulated UART.
    ESP_ERROR_CHECK(wendy_core_set_boot_radios(false, false));
    ESP_ERROR_CHECK(wendy_core_init());

    for (unsigned heartbeat = 1; ; heartbeat++) {
        printf("scene-camera app running, heartbeat %u\n", heartbeat);
        fflush(stdout);
        vTaskDelay(pdMS_TO_TICKS(1000));
    }
}
