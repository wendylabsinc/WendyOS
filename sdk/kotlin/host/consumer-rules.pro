# JNI entry points and callbacks are resolved by their binary names.
-keep class dev.wendy.kit.NativeBridge { *; }
-keep class dev.wendy.kit.PlatformServices { public byte[] invoke(byte[]); }
