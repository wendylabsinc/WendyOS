#ifndef WENDY_VPN_BRIDGE_H
#define WENDY_VPN_BRIDGE_H
#include "../../../Host/Sources/CWendyHost/include/BridgeTypes.h"
char *WVPNStart(WDVPNConfig *config);
void WVPNStop(void);
char *WVPNConfiguration(void);
char *WVPNRefresh(void);
int WVPNHealthy(void);
void WVPNWrite(void *bytes, int length);
int WVPNRead(void *bytes, int capacity);
void WVPNFree(char *pointer);
#endif
