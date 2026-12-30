#ifndef WENDY_BRIDGE_TYPES_H
#define WENDY_BRIDGE_TYPES_H
#include <stdint.h>
#include <stddef.h>

typedef enum { WD_TRANSPORT_LAN, WD_TRANSPORT_MESH, WD_TRANSPORT_CLOUD, WD_TRANSPORT_USB } WDTransport;
typedef enum { WD_APP_STOPPED, WD_APP_RUNNING, WD_APP_CRASH_LOOPING, WD_APP_UNKNOWN } WDAppState;
typedef enum {
    WD_EVENT_LOGIN_URL = 1, WD_EVENT_LOGIN_DONE, WD_EVENT_LOGIN_ERROR,
    WD_EVENT_LOG, WD_EVENT_LOGS_ERROR, WD_EVENT_VIDEO, WD_EVENT_CAMERA_ERROR, WD_EVENT_JPEG, WD_EVENT_THERMAL,
    WD_EVENT_VPN_ERROR
} WDEventKind;

// All returned memory is C-owned. Free the root with its matching Free function.
// Nested pointers live until that call; clients must copy anything they retain.
// Input strings/arrays are borrowed for the duration of the call, never mutated.
// Stable ABI values, mirrored by internal/shared/failure and Swift's failure enums.
// Zero is the fallback for an unknown value. Never renumber existing values.
enum {
    WD_ERROR_UNKNOWN = 0, WD_ERROR_AUTHENTICATION_REQUIRED = 1,
    WD_ERROR_CREDENTIALS_EXPIRED = 2, WD_ERROR_ACCOUNT_MISMATCH = 3,
    WD_ERROR_ACCESS_DENIED = 4, WD_ERROR_IDENTITY_MISMATCH = 5,
    WD_ERROR_SECURE_CONNECTION_REJECTED = 6, WD_ERROR_NETWORK_UNAVAILABLE = 7,
    WD_ERROR_LOCAL_NETWORK_DENIED = 8, WD_ERROR_AGENT_UPDATE_REQUIRED = 9,
    WD_ERROR_STORAGE_FULL = 10, WD_ERROR_PORT_IN_USE = 11,
    WD_ERROR_SERVICE_BUSY = 12, WD_ERROR_CANCELLED = 13
};
enum {
    WD_REMEDY_NONE = 0, WD_REMEDY_RETRY = 1, WD_REMEDY_SIGN_IN = 2,
    WD_REMEDY_CHOOSE_ACCOUNT = 3, WD_REMEDY_OPEN_NETWORK_SETTINGS = 4,
    WD_REMEDY_CHECK_CLOCK = 5, WD_REMEDY_UPDATE_AGENT = 6,
    WD_REMEDY_REVIEW_IDENTITY = 7, WD_REMEDY_FREE_STORAGE = 8,
    WD_REMEDY_CHOOSE_PORT = 9, WD_REMEDY_WAIT = 10
};
typedef struct { char *message; int32_t can_forget_identity; int32_t error_code, remedy; } WDStatus;
typedef struct { char *state; char *detail; } WDMeshSummary;
typedef struct { char *id, *name, *selector, *address; WDTransport transport; int32_t lite, requires_mtls; } WDDevice;
typedef struct { char *name; WDAppState state; } WDService;
typedef struct {
    char *name, *version, *termination_reason;
    WDAppState state;
    WDService *services; size_t service_count;
    uint32_t http_port;
} WDApp;
typedef struct { uint32_t id; char *name, *path, *stable_id; int32_t thermal; char *topic; int32_t ros2; int32_t lite, lite_preferred; uint32_t lite_input; } WDCamera;
typedef struct {
 char *model_revision, *provenance;
 double x, y, z, qx, qy, qz, qw;
 int32_t method;
 int64_t observed_ms, valid_until_ms;
} WDSiteCameraPose;
typedef struct {
 char *stable_id, *capture_mode, *note, *distortion_model;
 uint64_t revision;
 int32_t has_intrinsics, measured;
 uint32_t width, height;
 double fx, fy, cx, cy, k1, k2, p1, p2, k3;
 WDSiteCameraPose *poses; size_t pose_count;
} WDCameraMetadata;
typedef struct { WDStatus status; WDCameraMetadata *items; size_t count; } WDCameraMetadataResult;
typedef struct {
 char *stable_id, *model_revision, *note, *capture_mode, *pose_provenance;
 uint64_t expected_revision;
 uint32_t width, height, inliers;
 int32_t lens_measured, lens_only;
 double fx, fy, cx, cy, k1, k2, p1, p2, k3;
 double x, y, z, qx, qy, qz, qw, rms;
 int64_t observed_ms, valid_until_ms;
} WDCameraAlignmentInput;
typedef struct { char *selector, *name; } WDRouteInput;
typedef struct { char *selector, *name, *address, *host; } WDRoute;
typedef struct { char *endpoint, *token; WDRoute *routes; size_t route_count; char *internet_address4, *internet_address6; int internet_mtu; char *bootstrap_directory, *gateway; } WDVPNConfig;
typedef enum { WD_LOG_UNKNOWN, WD_LOG_TRACE, WD_LOG_DEBUG, WD_LOG_INFO, WD_LOG_WARN, WD_LOG_ERROR, WD_LOG_FATAL } WDLogLevel;
typedef struct { uint64_t timestamp_ns; WDLogLevel level; char *body, *app, *service; } WDLogRecord;
// Thermal image bytes are packed RGBA8 from the same frame as these extrema.
// Raw values have no implied temperature unit. Coordinates are sensor pixels.
typedef struct {
 uint32_t width, height, cold_x, cold_y, hot_x, hot_y;
 uint16_t cold_raw, hot_raw;
 uint64_t timestamp_ns;
 int32_t has_temperature, allow_scale_override;
 double kelvin_per_count, kelvin_offset;
 // Asynchronous camera summary; zero timestamp means unavailable.
 uint64_t summary_updated_ns;
 uint32_t summary_cold_x, summary_cold_y, summary_hot_x, summary_hot_y;
 double summary_cold_celsius, summary_hot_celsius;
} WDThermalFrame;
typedef struct {
    WDThermalFrame thermal;
    WDLogRecord log;
    WDEventKind kind;
    uint64_t session, stream;
    int32_t error_code, remedy; // Stable failure codes, zero for non-error events.
    char *text;                 // Text events only; NULL for video/login-done.
    uint8_t *bytes; size_t byte_count; // H.264 for WD_EVENT_VIDEO; complete JPEG for WD_EVENT_JPEG.
} WDEvent;

typedef enum { WD_ACCOUNT_SIGNED_OUT, WD_ACCOUNT_SIGNED_IN, WD_ACCOUNT_NEEDS_LOGIN } WDAccountState;
typedef struct { WDStatus status; WDAccountState state; char *context, *cloud, *email; } WDAccountResult;
typedef struct { WDAccountState state; char *context, *cloud, *email; int32_t active; char *organization_id, *organization_name; } WDAccountEntry;
typedef struct { WDStatus status; WDAccountEntry *items; size_t count; } WDAccountsResult;
typedef struct { WDStatus status; WDDevice *items; size_t count; } WDDevicesResult;
typedef struct { WDStatus status; WDApp *items; size_t count; } WDAppsResult;
typedef struct { WDStatus status; char *url; } WDOpenAppResult;
typedef struct { WDStatus status; WDCamera *items; size_t count; } WDCamerasResult;
typedef struct { WDStatus status; uint64_t session; int32_t lite; } WDConnectionResult;
typedef struct { WDStatus status; WDVPNConfig config; } WDVPNResult;
typedef struct { WDEvent *items; size_t count; } WDEvents;
typedef struct { int32_t available; double value; } WDOptionalDouble;
typedef struct { uint32_t index; char *name; double utilization; int64_t memory_used, memory_total; WDOptionalDouble temperature, power; } WDGPU;
typedef struct { char *name; double celsius; } WDThermal;
typedef enum { WD_BATTERY_UNKNOWN, WD_BATTERY_CHARGING, WD_BATTERY_DISCHARGING, WD_BATTERY_FULL, WD_BATTERY_NOT_CHARGING } WDBatteryState;
typedef struct { int32_t available; double percent; WDBatteryState state; int32_t has_estimate; int64_t seconds_remaining; } WDBattery;
typedef struct {
 char *id, *app, *name; WDAppState state; WDOptionalDouble cpu; int64_t memory; int32_t is_service;
} WDResourceRow;
typedef struct {
 WDStatus status; int32_t has_host; WDOptionalDouble cpu; uint32_t cpu_count;
 int64_t memory_used, memory_total;
 int32_t has_disk; char *disk_mount, *disk_error; int64_t disk_used, disk_total;
 WDBattery battery;
 WDGPU *gpus; size_t gpu_count;
 WDThermal *thermals; size_t thermal_count;
 WDResourceRow *rows; size_t row_count;
} WDResourcesResult;
typedef struct { char *protocol, *address; uint32_t port; } WDPort;
typedef struct { WDStatus status; WDPort *items; size_t count; } WDPortsResult;

typedef struct { char *id, *name; } WDOrganization;
typedef struct { WDStatus status; WDOrganization *items; size_t count; } WDOrganizationsResult;
typedef struct { char *id, *name, *email, *role_id, *profile_error; } WDCloudMember;
typedef struct { char *id, *name, *description; char **permissions; size_t permission_count; } WDCloudRole;
typedef enum { WD_PRINCIPAL_UNKNOWN, WD_PRINCIPAL_USER, WD_PRINCIPAL_GROUP, WD_PRINCIPAL_DEVICE } WDPrincipalType;
typedef enum { WD_TARGET_UNKNOWN, WD_TARGET_DEVICE, WD_TARGET_SITE, WD_TARGET_TAG, WD_TARGET_ALL } WDAccessTarget;
typedef enum { WD_ACCESS_UNKNOWN, WD_ACCESS_ALLOW, WD_ACCESS_DENY } WDAccessEffect;
typedef struct {
 char *id, *principal_id, *principal_name, *target_id, *target_name;
 WDPrincipalType principal_type; WDAccessTarget target_type; WDAccessEffect effect;
} WDAccessEntry;
typedef struct { char *id, *role; int64_t expires; int32_t revoked; } WDCloudInvite;
typedef struct {
 WDStatus status; char *name;
 WDCloudMember *members; size_t member_count;
 WDCloudRole *roles; size_t role_count;
 WDOrganization *devices; size_t device_count;
 WDAccessEntry *access; size_t access_count;
 WDCloudInvite *invites; size_t invite_count;
 char **permissions; size_t permission_count;
 char *team_error, *roles_error, *devices_error, *access_error, *invites_error, *permissions_error;
} WDOrganizationResult;
typedef struct { WDStatus status; char *link; } WDInviteLinkResult;
#endif
