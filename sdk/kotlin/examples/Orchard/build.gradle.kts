plugins {
    id("com.android.application") version "8.13.2"
    id("org.jetbrains.kotlin.android") version "2.3.20"
    id("org.jetbrains.kotlin.plugin.compose") version "2.3.20"
}
android {
    namespace = "example.orchard"
    compileSdk = 36
    buildFeatures { compose = true }
    buildTypes {
        release {
            isMinifyEnabled = true
            isShrinkResources = true
            proguardFiles(getDefaultProguardFile("proguard-android-optimize.txt"))
        }
    }
    defaultConfig { minSdk = 28; targetSdk = 36 }
    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }
}
kotlin { compilerOptions { jvmTarget.set(org.jetbrains.kotlin.gradle.dsl.JvmTarget.JVM_17) } }


dependencies {
    implementation("androidx.browser:browser:1.9.0")
    implementation("androidx.lifecycle:lifecycle-viewmodel-ktx:2.10.0")
    testImplementation("junit:junit:4.13.2")
    implementation(platform("androidx.compose:compose-bom:2026.03.01"))
    implementation("androidx.lifecycle:lifecycle-runtime-compose:2.10.0")
    if (providers.gradleProperty("wendyRepository").isPresent) {
        val version = providers.gradleProperty("wendyVersion").getOrElse("0.1.0-local")
        implementation("dev.wendy:wendy-kit:$version")
    } else {
        implementation(files("WendyKit.aar"))
    }
    implementation("androidx.activity:activity-compose:1.12.1")
    implementation("androidx.compose.material3:material3")
    implementation("org.jetbrains.kotlinx:kotlinx-coroutines-android:1.9.0")
}
// Only build-time deployment values can select an OAuth authority or redirect.
val callbackHost = providers.gradleProperty("orchard.callbackHost").orNull
if (callbackHost != null) {
    require(callbackHost.contains('.') && callbackHost.length <= 253 && callbackHost.split('.').all {
        it.length <= 63 && it.matches(Regex("[a-z0-9](?:[a-z0-9-]*[a-z0-9])?"))
    }) { "orchard.callbackHost must be a lowercase domain name without a scheme, port or path" }
}
android {
    defaultConfig {
        manifestPlaceholders["callbackHost"] = callbackHost ?: "orchard.example.invalid"
        resValue("string", "callback_host", callbackHost.orEmpty())
        for (name in listOf("auth_base", "client_id", "identity_resource", "identity_endpoint", "cloud_resource", "cloud_grpc", "relay_issuer")) {
            val value = providers.gradleProperty("orchard.$name").orElse("").get()
            require(callbackHost == null || value.isNotBlank()) { "Missing orchard.$name for browser sign-in" }
            resValue("string", "orchard_$name", value)
        }
    }
}
