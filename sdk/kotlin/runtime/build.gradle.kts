plugins { id("com.android.library") }

// One JNI library for every combination of Kotlin SDK modules.
android {
    namespace = "dev.wendy.android.runtime"
    compileSdk = 36
    defaultConfig {
        minSdk = 28
        ndk { abiFilters += (System.getenv("WENDY_ANDROID_ABIS") ?: "arm64-v8a,x86_64").split(",").map { it.trim() } }
    }
    sourceSets["main"].jniLibs.srcDir(layout.buildDirectory.dir("generated/jniLibs"))
}

val buildGo by tasks.registering(Exec::class) {
    commandLine("bash", "build-go.sh")
    doNotTrackState("Go tracks transitive sources, embedded assets and toolchain changes in its build cache.")
    outputs.dir(layout.buildDirectory.dir("generated/jniLibs"))
}
tasks.named("preBuild").configure { dependsOn(buildGo) }
