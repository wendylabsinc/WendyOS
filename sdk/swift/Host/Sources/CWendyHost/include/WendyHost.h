#ifndef WENDY_HOST_H
#define WENDY_HOST_H
#include "BridgeTypes.h"
#include "LocalResetTypes.h"
typedef struct { char *name; int32_t value, minimum, maximum, step; int mutable; } WDCameraControl;
typedef struct { WDStatus status; WDCameraControl *items; size_t count; } WDCameraControlsResult;
WDCameraControlsResult *WDCameraControls(uint64_t session, uint32_t camera, char *stable_id, char *name, int32_t value);
void WDCameraControlsFree(WDCameraControlsResult *value);
WDCameraMetadataResult *WDCameraMetadataList(uint64_t session);
WDStatus *WDCameraAlignmentSave(uint64_t session, WDCameraAlignmentInput *input);
void WDCameraMetadataFree(WDCameraMetadataResult *value);
#include "UnitreeTypes.h"
#include "SiteRobotTypes.h"

WDAccountResult *WDAccount(void);
WDAccountsResult *WDAccounts(void);
void WDAccountsFree(WDAccountsResult *value);
void WDAccountFree(WDAccountResult *value);
WDStatus *WDProtectMobileProfile(char *directory);
WDStatus *WDProtectObsoleteMobileProfile(char *directory);
WDStatus *WDInitializeMobile(char *directory);
WDStatus *WDSetMobileState(int32_t active, char *account, char *organization);
WDMeshSummary *WDMobileMeshSummary(void);
void WDMeshSummaryFree(WDMeshSummary *value);
WDStatus *WDInitialize(char *cli_path);
WDStatus *WDVerifyFirstBoot(char *address, char *board, char *version, int32_t require_enrollment);
typedef struct { char *key, *value; } WDInstallAnswer;
typedef struct {
    char *board, *method, *version, *target, *name, *ssid, *password;
    int openNetwork, acceptOpenAccess;
    WDInstallAnswer *answers;
    size_t count;
} WDInstallRequest;
typedef struct { char **items; size_t count; } WDInstallStrings;
typedef struct {
    WDStatus status;
    uint64_t ticket;
    int running, verifiesStartup;
    char *title, *detail, *version, *question, *suggestion;
    WDInstallStrings options, labels, warnings;
} WDInstallResult;
WDInstallResult *WDInstallAgentCommand(int linuxTarget);
WDInstallResult *WDInstallTargets(int serial);
WDInstallResult *WDInstallQuestion(WDInstallRequest *request);
WDInstallResult *WDInstallReview(WDInstallRequest *request);
WDStatus *WDInstallStart(uint64_t ticket, char *confirmation);
WDInstallResult *WDInstallStatus(uint64_t ticket);
void WDInstallCancel(uint64_t ticket);
void WDInstallDiscard(uint64_t ticket);
void WDInstallFree(WDInstallResult *result);
WDDevicesResult *WDNearby(void);
WDDevicesResult *WDCloud(void);
WDStatus *WDLogin(int32_t development);
WDStatus *WDCancelLogin(void);
uint64_t WDBeginConnection(void);
WDConnectionResult *WDConnect(char *selector, uint64_t request, int32_t requires_mtls);
WDConnectionResult *WDForgetIdentityAndReconnect(char *selector, uint64_t request, int32_t requires_mtls);
WDStatus *WDDisconnect(void);
WDAppsResult *WDApps(void);
WDOpenAppResult *WDOpenTwin(uint64_t session, char *directory);
WDOpenAppResult *WDOpenApp(char *app, uint64_t session);
void WDOpenAppFree(WDOpenAppResult *value);
WDStatus *WDStartApp(char *app, uint64_t session);
WDStatus *WDStopApp(char *app, uint64_t session);
WDStatus *WDDeleteApp(char *app, uint64_t session);
WDCamerasResult *WDCameras(void);
WDStatus *WDStartLogs(char *app, uint64_t stream, uint64_t session);
WDStatus *WDStopLogs(uint64_t stream, uint64_t session);
WDStatus *WDStartCamera(uint32_t camera, uint64_t stream, uint64_t session, char *stable_id);
WDStatus *WDStopCamera(uint32_t camera, uint64_t stream, uint64_t session);
WDStatus *WDStopCameras(uint64_t session);
WDVPNResult *WDStartVPN(WDRouteInput *routes, size_t count, char *gateway);
WDStatus *WDStopVPN(void);
WDStatus *WDShutdown(void);
WDEvents *WDPollEvents(void);
// Only one global reader may dispatch host events. Create returns 0 when
// unavailable. Wait returns 1 for readiness without consuming events, or 0
// on cancellation. Cancel releases ownership and wakes the current waiter.
uint64_t WDEventReaderCreate(void);
int32_t WDEventReaderWait(uint64_t reader);
WDEvents *WDEventReaderRead(uint64_t reader);
// Wait through filtered batches until an event arrives or the reader retires.
WDEvents *WDEventReaderNext(uint64_t reader);
void WDEventReaderCancel(uint64_t reader);
uint64_t WDPreviewCreate(void);
WDCamerasResult *WDPreviewCameras(uint64_t preview, char *selector, int32_t secure);
WDStatus *WDPreviewPlay(uint64_t preview, char *stable_id);
WDEvents *WDPreviewPoll(uint64_t preview);
// One consumer per preview. Wait returns an empty batch after cancellation
// or retirement. Like Poll, every returned batch must be freed with WDEventsFree.
WDEvents *WDPreviewWait(uint64_t preview);
void WDPreviewCancel(uint64_t preview);
void WDPreviewClose(uint64_t preview);
WDAppsResult *WDPreviewApps(uint64_t preview);
WDOpenAppResult *WDPreviewOpenApp(uint64_t preview, char *app);
WDResourcesResult *WDResources(uint64_t session);
WDPortsResult *WDPorts(char *app, uint64_t session);
void WDResourcesFree(WDResourcesResult *value);
void WDPortsFree(WDPortsResult *value);

void WDStatusFree(WDStatus *value);
void WDDevicesFree(WDDevicesResult *value);
void WDAppsFree(WDAppsResult *value);
void WDCamerasFree(WDCamerasResult *value);
void WDConnectionFree(WDConnectionResult *value);
void WDVPNFree(WDVPNResult *value);
void WDEventsFree(WDEvents *value);

WDOrganizationsResult *WDOrganizations(char *account);
void WDOrganizationsFree(WDOrganizationsResult *value);
WDOrganizationResult *WDOrganizationOverview(char *account, char *org);
WDOrganizationResult *WDDeviceAccess(char *account, char *org, char *device);
void WDOrganizationFree(WDOrganizationResult *value);
WDStatus *WDAddMember(char *account, char *org, char *email, char *role);
WDStatus *WDSetMemberRole(char *account, char *org, char *user, char *role);
WDStatus *WDRemoveMember(char *account, char *org, char *user);
WDInviteLinkResult *WDCreateInvite(char *account, char *org, char *role, int64_t expires);
void WDInviteLinkFree(WDInviteLinkResult *value);
WDStatus *WDRevokeInvite(char *account, char *org, char *id);
WDStatus *WDCreateAccess(char *account, char *org, char *user, char *device, WDAccessEffect effect);
WDStatus *WDDeleteAccess(char *account, char *org, char *id);
#include "AutomationTypes.h"
#include "VisualizerTypes.h"
#include "ChatTypes.h"
#include "ModelLibraryTypes.h"
#include "FleetTypes.h"
#include "SettingsTypes.h"
#include "OSUpdateTypes.h"
#include "SensorTypes.h"
#include "EnrollmentTypes.h"
#ifdef __APPLE__
#include <TargetConditionals.h>
#if TARGET_OS_OSX
#include "SimulatorTypes.h"
#include "AccountPickerTypes.h"
#endif
#endif
#endif
