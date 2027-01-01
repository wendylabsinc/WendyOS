#import <CoreBluetooth/CoreBluetooth.h>
#import <Foundation/Foundation.h>
#include <stdlib.h>
#include <string.h>
#include "scan_darwin.h"

// ── WendyBLEScanSession ─────────────────────────────────────────────
// A long-lived CoreBluetooth scan. Unlike the one-shot scanner in
// shared/discovery, this keeps scanning until stopped and lets Go sample the
// accumulated set whenever it likes, so there is no cgo->Go callback and
// nothing ever calls into Go from a CoreBluetooth thread.

@interface WendyBLEScanSession : NSObject <CBCentralManagerDelegate>

@property (nonatomic, strong) CBCentralManager *centralManager;
@property (nonatomic, strong) dispatch_queue_t bleQueue;
// discovered maps peripheral UUID string -> device dictionary. Guarded by
// discoveredLock: the delegate writes it on bleQueue while Go reads it from
// whatever goroutine calls snapshot.
@property (nonatomic, strong) NSMutableDictionary<NSString *, NSDictionary *> *discovered;
@property (nonatomic, strong) NSLock *discoveredLock;
@property (nonatomic) dispatch_semaphore_t readySem;

@end

@implementation WendyBLEScanSession

- (instancetype)init {
    self = [super init];
    if (self) {
        _discovered = [NSMutableDictionary new];
        _discoveredLock = [[NSLock alloc] init];
        _readySem = dispatch_semaphore_create(0);
        _bleQueue = dispatch_queue_create("sh.wendy.ble.scan.session", DISPATCH_QUEUE_SERIAL);
        _centralManager = [[CBCentralManager alloc] initWithDelegate:self
                                                               queue:_bleQueue
                                                             options:nil];
    }
    return self;
}

#pragma mark - CBCentralManagerDelegate

- (void)centralManagerDidUpdateState:(CBCentralManager *)central {
    switch (central.state) {
        case CBManagerStatePoweredOn:
        case CBManagerStatePoweredOff:
        case CBManagerStateUnauthorized:
        case CBManagerStateUnsupported:
            // A definitive adapter state is available.
            dispatch_semaphore_signal(self.readySem);
            break;
        default:
            // Resetting / unknown — keep waiting.
            break;
    }
}

- (void)centralManager:(CBCentralManager *)central
 didDiscoverPeripheral:(CBPeripheral *)peripheral
     advertisementData:(NSDictionary<NSString *, id> *)advertisementData
                  RSSI:(NSNumber *)RSSI {

    NSString *address = peripheral.identifier.UUIDString;
    if (address.length == 0) {
        return;
    }

    // The advertised local name is the live value; peripheral.name is
    // CoreBluetooth's cache (the GATT device name once the OS has connected)
    // and may be stale, so it is only a fallback.
    NSString *name = advertisementData[CBAdvertisementDataLocalNameKey];
    if (name.length == 0) {
        name = peripheral.name;
    }
    if (name == nil) {
        name = @"";
    }

    // CBUUID.UUIDString gives four hex characters for a 16-bit UUID and full
    // 128-bit form otherwise. Go's CanonicalUUID normalizes both.
    NSArray<CBUUID *> *serviceUUIDs = advertisementData[CBAdvertisementDataServiceUUIDsKey];
    NSMutableArray<NSString *> *uuidStrings = [NSMutableArray arrayWithCapacity:serviceUUIDs.count];
    for (CBUUID *svc in serviceUUIDs) {
        NSString *s = svc.UUIDString;
        if (s.length > 0) {
            [uuidStrings addObject:s];
        }
    }
    NSDictionary<CBUUID *, NSData *> *serviceData = advertisementData[CBAdvertisementDataServiceDataKey];
    NSMutableDictionary *rawData = [NSMutableDictionary dictionary];
    for (CBUUID *key in serviceData) {
        NSData *data=serviceData[key];
        if (data.length>512 || rawData.count>=8) {continue;}
        rawData[key.UUIDString]=[data copy];
        if (![uuidStrings containsObject:key.UUIDString]) {[uuidStrings addObject:key.UUIDString];}
    }
    NSString *advertisementName=advertisementData[CBAdvertisementDataLocalNameKey];
    double observed=[NSDate date].timeIntervalSince1970;
    NSString *joined = [uuidStrings componentsJoinedByString:@","];

    [self.discoveredLock lock];
    NSDictionary *existing = self.discovered[address];
    // A background mesh join may scan for days. Bound even unrelated radio
    // advertisements before they cross the native bridge.
    if (!existing && self.discovered.count >= 1024) {
        NSString *oldest = nil;
        for (NSString *key in self.discovered) {
            if (!oldest || [self.discovered[key][@"last_seen"] doubleValue] < [self.discovered[oldest][@"last_seen"] doubleValue]) {
                oldest = key;
            }
        }
        if (oldest) { [self.discovered removeObjectForKey:oldest]; }
    }
    // Preserve fields a later, sparser advertisement omits: a device may
    // advertise its name and its service UUIDs in different packets.
    if (existing) {
        if (name.length == 0) {
            name = existing[@"name"];
        }
        if (joined.length == 0) {
            joined = existing[@"service_uuids"];
        }
    }
    self.discovered[address] = @{
        @"name": name ?: @"",
        @"service_uuids": joined ?: @"",
        @"rssi": RSSI ?: @0,
        @"service_data": serviceData ? [rawData copy] : (existing[@"service_data"] ?: @{}),
        @"service_data_seen": serviceData ? @(observed) : (existing[@"service_data_seen"] ?: @0),
        @"advertisement_name": advertisementName ?: (existing[@"advertisement_name"] ?: @""),
        @"advertisement_name_seen": advertisementName ? @(observed) : (existing[@"advertisement_name_seen"] ?: @0),
        @"last_seen": @(observed),
    };
    [self.discoveredLock unlock];
}

#pragma mark - Session control

static WendyBLEState authorizationState(CBManagerAuthorization authorization) {
    switch (authorization) {
        case CBManagerAuthorizationRestricted: return WendyBLERestricted;
        case CBManagerAuthorizationDenied: return WendyBLEDenied;
        default: return WendyBLEReady; // Let CoreBluetooth resolve undetermined access.
    }
}

static WendyBLEState authorizationFailure(void) {
    if (@available(macOS 10.15, iOS 13.1, *)) {
        return authorizationState(CBManager.authorization);
    }
    return WendyBLEReady;
}

static WendyBLEState adapterState(CBManagerState state) {
    switch (state) {
        case CBManagerStatePoweredOn: return WendyBLEReady;
        case CBManagerStatePoweredOff: return WendyBLEPoweredOff;
        case CBManagerStateUnsupported: return WendyBLEUnsupported;
        case CBManagerStateUnauthorized:
            return authorizationFailure() == WendyBLERestricted ? WendyBLERestricted : WendyBLEDenied;
        default: return WendyBLETimeout;
    }
}

- (WendyBLEState)waitForReady:(int)timeoutSeconds {
    dispatch_semaphore_wait(self.readySem,
        dispatch_time(DISPATCH_TIME_NOW, (int64_t)timeoutSeconds * NSEC_PER_SEC));
    __block WendyBLEState state;
    dispatch_sync(self.bleQueue, ^{
        state = adapterState(self.centralManager.state);
    });
    return state;
}

- (BOOL)startScanning {
    // AllowDuplicates YES so RSSI and late-arriving advertisement fields keep
    // refreshing for the whole session; the one-shot scanner in
    // shared/discovery passes NO because it only needs each device once.
    // Services nil so nothing is filtered out here — see scan_darwin.h.
    __block BOOL started = NO;
    dispatch_sync(self.bleQueue, ^{
        if (self.centralManager.state == CBManagerStatePoweredOn) {
            [self.centralManager scanForPeripheralsWithServices:nil options:@{
                CBCentralManagerScanOptionAllowDuplicatesKey: @YES
            }];
            started = self.centralManager.isScanning;
        }
    });
    return started;
}

- (void)stopScanning {
    dispatch_sync(self.bleQueue, ^{
        if (self.centralManager.isScanning) {
            [self.centralManager stopScan];
        }
    });
}

- (WendyBLEScanSnapshot)buildSnapshot {
    __block BOOL active;
    __block WendyBLEState state;
    dispatch_sync(self.bleQueue, ^{
        state = adapterState(self.centralManager.state);
        active = state == WendyBLEReady && self.centralManager.isScanning;
    });
    if (!active) {
        return (WendyBLEScanSnapshot){NULL, 0, strdup("Bluetooth discovery is no longer running"), state};
    }
    [self.discoveredLock lock];
    NSArray<NSString *> *addresses = [self.discovered allKeys];
    int count = (int)addresses.count;
    if (count == 0) {
        [self.discoveredLock unlock];
        return (WendyBLEScanSnapshot){NULL, 0, NULL};
    }

    WendyBLEScanDeviceC *devices = (WendyBLEScanDeviceC *)calloc(count, sizeof(WendyBLEScanDeviceC));
    if (devices == NULL) {
        [self.discoveredLock unlock];
        return (WendyBLEScanSnapshot){NULL, 0, strdup("out of memory building BLE scan snapshot")};
    }
    for (int i = 0; i < count; i++) {
        NSString *address = addresses[i];
        NSDictionary *d = self.discovered[address];
        devices[i].address = strdup([address UTF8String]);
        devices[i].name = strdup([(d[@"name"] ?: @"") UTF8String]);
        devices[i].service_uuids = strdup([(d[@"service_uuids"] ?: @"") UTF8String]);
        devices[i].advertisement_name=strdup([(d[@"advertisement_name"] ?: @"") UTF8String]);
        devices[i].advertisement_name_seen=[d[@"advertisement_name_seen"] doubleValue];
        devices[i].service_data_seen=[d[@"service_data_seen"] doubleValue];
        NSDictionary<NSString *,NSData *> *parts=d[@"service_data"];
        devices[i].service_data_count=parts.count;
        if (parts.count) {
            devices[i].service_data=calloc(parts.count,sizeof(WendyBLEServiceDataC));
            if (!devices[i].service_data) {
                wendy_blescan_free_snapshot((WendyBLEScanSnapshot){devices,count,NULL});
                [self.discoveredLock unlock];
                return (WendyBLEScanSnapshot){NULL,0,strdup("out of memory copying advertisement data")};
            }
            size_t index=0;
            for (NSString *key in parts) {
                NSData *data=parts[key];
                WendyBLEServiceDataC *part=&devices[i].service_data[index++];
                part->uuid=strdup(key.UTF8String);
                part->size=data.length;
                if(data.length){
                    part->bytes=malloc(data.length);
                    if(!part->bytes){
                        wendy_blescan_free_snapshot((WendyBLEScanSnapshot){devices,count,NULL});
                        [self.discoveredLock unlock];
                        return (WendyBLEScanSnapshot){NULL,0,strdup("out of memory copying advertisement bytes")};
                    }
                    memcpy((void *)part->bytes,data.bytes,data.length);
                }
            }
        }
        devices[i].last_seen = [d[@"last_seen"] doubleValue];
        devices[i].rssi = [d[@"rssi"] intValue];
    }
    [self.discoveredLock unlock];

    return (WendyBLEScanSnapshot){devices, count, NULL};
}

@end

#pragma mark - C entry points

WendyBLEState wendy_blescan_check(void) {
    @autoreleasepool {
        WendyBLEState state = authorizationFailure();
        if (state != WendyBLEReady) return state;
        // A full session with a delegate, not just a manager: the abort from a
        // sandboxed terminal happens asynchronously when CoreBluetooth reaches
        // bluetoothd over XPC, so the state callback has to actually fire.
        WendyBLEScanSession *session = [[WendyBLEScanSession alloc] init];
        return [session waitForReady:5];
    }
}

WendyBLEScanHandle wendy_blescan_start(int ready_timeout_seconds, WendyBLEState *state) {
    @autoreleasepool {
        *state = authorizationFailure();
        if (*state != WendyBLEReady) return NULL;
        WendyBLEScanSession *session = [[WendyBLEScanSession alloc] init];
        *state = [session waitForReady:ready_timeout_seconds];
        if (*state != WendyBLEReady) return NULL;
        if (![session startScanning]) {
            *state = WendyBLEFailed;
            return NULL;
        }
        // Hand ARC's reference to the caller; wendy_blescan_stop takes it back.
        return (WendyBLEScanHandle)CFBridgingRetain(session);
    }
}

WendyBLEScanSnapshot wendy_blescan_snapshot(WendyBLEScanHandle handle) {
    if (handle == NULL) {
        return (WendyBLEScanSnapshot){NULL, 0, strdup("BLE scan session is not running")};
    }
    @autoreleasepool {
        WendyBLEScanSession *session = (__bridge WendyBLEScanSession *)handle;
        return [session buildSnapshot];
    }
}

void wendy_blescan_free_snapshot(WendyBLEScanSnapshot snapshot) {
    if (snapshot.error != NULL) {
        free((void *)snapshot.error);
    }
    if (snapshot.devices == NULL) {
        return;
    }
    for (int i = 0; i < snapshot.count; i++) {
        free((void *)snapshot.devices[i].address);
        free((void *)snapshot.devices[i].name);
        free((void *)snapshot.devices[i].service_uuids);
        free((void *)snapshot.devices[i].advertisement_name);
        if(snapshot.devices[i].service_data){
            for(size_t j=0;j<snapshot.devices[i].service_data_count;j++){
                free((void *)snapshot.devices[i].service_data[j].uuid);
                free((void *)snapshot.devices[i].service_data[j].bytes);
            }
            free(snapshot.devices[i].service_data);
        }
    }
    free(snapshot.devices);
}

void wendy_blescan_stop(WendyBLEScanHandle handle) {
    if (handle == NULL) {
        return;
    }
    @autoreleasepool {
        WendyBLEScanSession *session = (WendyBLEScanSession *)CFBridgingRelease(handle);
        [session stopScanning];
    }
}
