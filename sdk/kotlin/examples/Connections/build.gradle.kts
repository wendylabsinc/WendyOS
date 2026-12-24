plugins {
    id("com.android.application") version "8.13.2"
    id("org.jetbrains.kotlin.android") version "2.3.20"
    id("org.jetbrains.kotlin.plugin.compose") version "2.3.20"
}
android {
    namespace = "example.connections"
    compileSdk = 36
    buildFeatures { compose = true }
    buildTypes {
        release {
            isMinifyEnabled = true
            isShrinkResources = true
            proguardFiles(getDefaultProguardFile("proguard-android-optimize.txt"))
        }
    }
    defaultConfig { minSdk = 29; targetSdk = 36 }
    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }
}
kotlin { compilerOptions { jvmTarget.set(org.jetbrains.kotlin.gradle.dsl.JvmTarget.JVM_17) } }

dependencies {
    val version = providers.gradleProperty("wendyVersion").getOrElse("0.1.0-local")
    implementation("dev.wendy:wendy-kit:$version")
    implementation("dev.wendy:wendy-ui:$version")
    implementation("dev.wendy:wendy-vpn:$version")
}
