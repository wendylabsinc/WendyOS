#ifndef WENDY_SITE_ROBOT_TYPES_H
#define WENDY_SITE_ROBOT_TYPES_H
#include "UnitreeTypes.h"
typedef struct { double x, z, y; } WDSiteRoutePoint;
typedef struct { double x, z, size, yaw; int32_t drop; } WDSiteRobotHazard;
typedef struct { double x, z, yaw, floor_y, rms, coverage; } WDSiteRobotCandidate;
typedef struct { WDStatus status; WDSiteRobotCandidate *items; size_t count; } WDSiteRobotCandidates;
typedef struct {
    WDStatus status;
    char *message;
    char *control_warning;
    int32_t pose, ready, aligned, moving, disconnected;
    int32_t arrival_timing, using_arrival_timing, timing_unavailable, scan_ready, measurements_ready;
    int32_t under_body_allowance, allow_unobserved_floor, look_state, look_direction;
    double x, z, yaw, floor_y;
    uint64_t observation_revision;
    WDSiteRoutePoint *route;
    size_t route_count;
    double *joints;
    size_t joint_count;
    WDSiteRobotHazard *hazards;
    size_t hazard_count;
    int32_t hazards_ready;
    int32_t local_map_supported, local_navigable;
    uint64_t local_epoch;
    double local_x, local_y, local_yaw, local_origin_x, local_origin_y, local_resolution;
    uint8_t *local_cells;
    size_t local_count, local_width;
    int32_t local_viewpoint_route;
    char *room_frame;
} WDSiteRobotState;
WDUnitreeConnection *WDSiteRobotOpen(uint64_t session, char *serial, char *frame);
WDSiteRobotState *WDSiteRobotPoll(uint64_t handle);
WDUnitreeVideoFrame *WDSiteRobotVideoNext(uint64_t handle);
void WDSiteRobotStateFree(WDSiteRobotState *state);
WDStatus *WDSiteRobotAlign(uint64_t handle, uint64_t sequence, char *frame, double x, double z, double floor_y, double yaw);
WDStatus *WDSiteRobotDestination(uint64_t handle, uint64_t sequence, char *frame, double x, double z, int32_t move);
WDStatus *WDSiteRobotLook(uint64_t handle, uint64_t sequence, int32_t direction);
void WDSiteRobotStop(uint64_t handle, uint64_t sequence);
WDStatus *WDSiteRobotArrivalTiming(uint64_t handle, uint64_t sequence, int32_t enabled);
WDStatus *WDSiteRobotUnderBodyAllowance(uint64_t handle, uint64_t sequence, int32_t enabled);
WDStatus *WDSiteRobotAllowUnobservedFloor(uint64_t handle, uint64_t sequence, int32_t enabled);
WDSiteRobotCandidates *WDSiteRobotLocalize(uint64_t handle, uint64_t sequence, char *frame, double *vertices, size_t vertex_count);
void WDSiteRobotCandidatesFree(WDSiteRobotCandidates *value);
WDStatus *WDSiteRobotConfirmLocalization(uint64_t handle, uint64_t sequence, uint64_t match_sequence, char *frame, int32_t candidate);
typedef struct { WDStatus status; char *json; } WDSiteRobotFusionResult;
WDSiteRobotFusionResult *WDSiteRobotFuse(uint64_t handle, uint64_t sequence, char *request);
WDSiteRobotFusionResult *WDSiteRobotRequest(uint64_t handle, char *request);
void WDSiteRobotFusionFree(WDSiteRobotFusionResult *value);
void WDSiteRobotClose(uint64_t handle);
#endif
