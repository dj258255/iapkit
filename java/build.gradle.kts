plugins {
    `java-library`
    `maven-publish`
}

group = "io.github.dj258255"
version = "0.1.0-SNAPSHOT"

java {
    toolchain { languageVersion = JavaLanguageVersion.of(21) }
    withSourcesJar()
}

repositories { mavenCentral() }

val bootVersion = "3.5.16"

dependencies {
    api(platform("org.springframework.boot:spring-boot-dependencies:$bootVersion"))
    annotationProcessor(platform("org.springframework.boot:spring-boot-dependencies:$bootVersion"))
    annotationProcessor("org.springframework.boot:spring-boot-configuration-processor")

    api("org.springframework.boot:spring-boot-starter-jdbc")
    api("org.springframework.boot:spring-boot-starter-web")
    implementation("org.springframework.boot:spring-boot-autoconfigure")

    // 스토어 어댑터. 애플은 공식 서버 라이브러리, 구글은 Play Developer API 클라이언트
    implementation("com.apple.itunes.storekit:app-store-server-library:5.2.0")
    implementation("com.google.apis:google-api-services-androidpublisher:v3-rev20261117-2.9.3")
    implementation("com.google.auth:google-auth-library-oauth2-http")

    runtimeOnly("org.postgresql:postgresql")

    // 운영 지표(이슈 #52). 선택 의존성이다. 앱에 MeterRegistry 빈이 있을 때만 쓰고, 없어도 키트는 그대로 돈다(배포 pom에는 들어가지 않는다)
    compileOnly("io.micrometer:micrometer-core")

    testImplementation("io.micrometer:micrometer-core")
    testImplementation("org.springframework.boot:spring-boot-starter-test")
    testImplementation("org.testcontainers:postgresql:1.21.4")
    testImplementation("org.testcontainers:junit-jupiter:1.21.4")
    testRuntimeOnly("org.junit.platform:junit-platform-launcher")
}

// 마이그레이션 SQL은 저장소 맨 위 migrations/ 한 벌을 Go판과 같이 쓴다(복사하지 않는다)
tasks.processResources {
    from("../migrations") {
        include("*.sql")
        include("modules.txt")
        into("iapkit/migrations")
    }
}

tasks.test {
    useJUnitPlatform()
    // 시험 DB는 환경 변수 TEST_DATABASE_URL(없으면 Testcontainers)
    environment("TEST_DATABASE_URL", System.getenv("TEST_DATABASE_URL") ?: "")
    testLogging {
        events("passed", "failed", "skipped")
        showStandardStreams = false
        exceptionFormat = org.gradle.api.tasks.testing.logging.TestExceptionFormat.FULL
    }
}

publishing {
    publications {
        create<MavenPublication>("maven") { from(components["java"]) }
    }
}
