# JNI entry points and callbacks are resolved by their binary names.
-keep class dev.wendy.android.NativeBridge { *; }
-keep class dev.wendy.android.PlatformServices { public byte[] invoke(byte[]); }
