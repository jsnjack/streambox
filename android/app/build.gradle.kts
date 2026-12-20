plugins {
    id("com.android.application")
    kotlin("plugin.serialization")
    kotlin("plugin.compose")
}

android {
    namespace = "io.github.jsnjack.streambox"
    compileSdk = 37
    buildToolsVersion = "37.0.0"

    defaultConfig {
        applicationId = "io.github.jsnjack.streambox"
        // Android 10: the relay runs on whatever tablet or old phone is at
        // hand. The few newer APIs (notification permission, local network
        // permission, background-start limits) are guarded by version.
        minSdk = 29
        targetSdk = 37
        // Stamped by the Makefile from monova (-PappVersion=x.y.z); the code
        // is derived so every release installs over the previous one.
        val appVersion = (project.findProperty("appVersion") as String?)
            ?.takeIf { it.isNotBlank() && it != "0.0.0" } ?: "0.0.1"
        val (major, minor, patch) = appVersion.split('.').map { it.takeWhile(Char::isDigit).toIntOrNull() ?: 0 }
        require(minor < 1_000 && patch < 1_000) { "appVersion $appVersion exceeds the version-code mapping" }
        versionCode = maxOf(1, major * 1_000_000 + minor * 1_000 + patch)
        versionName = appVersion
    }

    buildTypes {
        release {
            isMinifyEnabled = true
            isShrinkResources = true
            proguardFiles(getDefaultProguardFile("proguard-android-optimize.txt"), "proguard-rules.pro")
        }
        debug {
            isMinifyEnabled = false
        }
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }

    buildFeatures {
        compose = true
        buildConfig = true
    }

    testOptions {
        unitTests.isReturnDefaultValues = true
    }
}

// Every resolved library, direct or transitive, must match gradle.lockfile,
// so a build cannot use a version nobody reviewed; `make lock` writes it.
// Strict: a configuration missing from the lockfile fails the build too.
dependencyLocking {
    lockAllConfigurations()
    lockMode.set(LockMode.STRICT)
}

dependencies {
    implementation(platform("androidx.compose:compose-bom:2026.09.00"))
    implementation("androidx.compose.ui:ui")
    implementation("androidx.compose.foundation:foundation")
    implementation("androidx.compose.material3:material3")
    implementation("androidx.core:core-ktx:1.19.1")
    implementation("androidx.activity:activity-compose:1.13.0")
    implementation("androidx.lifecycle:lifecycle-viewmodel-compose:2.11.0")
    implementation("androidx.lifecycle:lifecycle-runtime-compose:2.11.0")
    // Relay protocol messages and the TV API's JSON.
    implementation("org.jetbrains.kotlinx:kotlinx-serialization-json:1.11.0")
    implementation("org.jetbrains.kotlinx:kotlinx-coroutines-android:1.11.0")
    testImplementation("junit:junit:4.13.2")
}
