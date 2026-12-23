plugins {
    id("com.android.library") version "8.13.2"
    id("org.jetbrains.kotlin.android") version "2.3.20"
    id("org.jetbrains.kotlin.plugin.compose") version "2.3.20"
}
android {
    namespace = "dev.wendy.camera"
    compileSdk = 36
    buildFeatures { compose = true }
    defaultConfig {
        minSdk = 28
        testInstrumentationRunner = "androidx.test.runner.AndroidJUnitRunner"
        consumerProguardFiles("consumer-rules.pro")
    }
    sourceSets["main"].jniLibs.setSrcDirs(emptyList<String>())
    sourceSets["main"].java.srcDir("playback")
    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }
}
kotlin { compilerOptions { jvmTarget.set(org.jetbrains.kotlin.gradle.dsl.JvmTarget.JVM_17) } }

// Go tracks transitive source and toolchain inputs. Never trust a leftover .so.
for (variant in listOf("debug", "release")) {
    val suffix = variant.replaceFirstChar { it.uppercase() }
    val buildNative = tasks.register<Exec>("build${suffix}Bridge") {
        commandLine("bash", "native.sh", variant)
    }
    android.sourceSets[variant].jniLibs.srcDir("build/generated/native/$variant")
    tasks.matching { it.name == "pre${suffix}Build" }.configureEach { dependsOn(buildNative) }
}

dependencies {
    api(platform("androidx.compose:compose-bom:2026.03.01"))
    implementation("androidx.lifecycle:lifecycle-runtime-compose:2.10.0")
    api("androidx.compose.ui:ui")
    api("org.jetbrains.kotlinx:kotlinx-coroutines-android:1.9.0")
    testImplementation("junit:junit:4.13.2")
    testImplementation("org.json:json:20251224")
    testImplementation("org.jetbrains.kotlinx:kotlinx-coroutines-test-jvm:1.9.0")
    androidTestImplementation("androidx.test:runner:1.7.0")
    androidTestImplementation("androidx.test:core:1.7.0")
}
