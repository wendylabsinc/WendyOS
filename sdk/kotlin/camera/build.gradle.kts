plugins {
    id("com.android.library")
    id("org.jetbrains.kotlin.android")
    id("org.jetbrains.kotlin.plugin.compose")
}

android {
    namespace = "dev.wendy.kit"
    compileSdk = 36
    defaultConfig {
        minSdk = 28
        consumerProguardFiles("../consumer-rules.pro")
    }
    sourceSets["main"].apply {
        manifest.srcFile("../src/main/AndroidManifest.xml")
        java.srcDir("../src/main/java")
    }
    buildFeatures { compose = true }
    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }
}

kotlin { compilerOptions { jvmTarget.set(org.jetbrains.kotlin.gradle.dsl.JvmTarget.JVM_17) } }

dependencies {
    api(project(":wendy-playback"))
    api(project(":wendy-host"))
    implementation(project(":wendy-runtime"))
    api(platform("androidx.compose:compose-bom:2026.03.01"))
    api("androidx.compose.ui:ui")
    implementation("androidx.lifecycle:lifecycle-runtime-compose:2.10.0")
    api("org.jetbrains.kotlinx:kotlinx-coroutines-android:1.9.0")
}
