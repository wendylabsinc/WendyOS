// Decoder-only dependency for apps that already embed a Go runtime.
plugins {
    id("com.android.library")
    id("org.jetbrains.kotlin.android")
}

// Each host owns its own intermediates. Independent builds may share the SDK checkout.
if (projectDir.parentFile != rootProject.projectDir) {
    layout.buildDirectory.set(rootProject.layout.buildDirectory.dir(name))
}

android {
    namespace = "dev.wendy.camera.player"
    compileSdk = 36
    defaultConfig { minSdk = 28 }
    sourceSets["main"].java.srcDir("../playback")
    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }
}
kotlin { compilerOptions { jvmTarget.set(org.jetbrains.kotlin.gradle.dsl.JvmTarget.JVM_17) } }

dependencies {
    api("org.jetbrains.kotlinx:kotlinx-coroutines-android:1.9.0")
}
