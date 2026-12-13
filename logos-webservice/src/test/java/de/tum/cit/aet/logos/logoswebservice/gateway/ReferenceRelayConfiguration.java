package de.tum.cit.aet.logos.logoswebservice.gateway;

import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Configuration;
import org.springframework.scheduling.concurrent.ThreadPoolTaskScheduler;
import org.springframework.web.servlet.config.annotation.AsyncSupportConfigurer;
import org.springframework.web.servlet.config.annotation.InterceptorRegistry;
import org.springframework.web.servlet.config.annotation.WebMvcConfigurer;

/** Wires the Java reference relay for its existing contract tests. */
@Configuration
class ReferenceRelayConfiguration implements WebMvcConfigurer {
    private final GatewayRelayCleanup cleanup = new GatewayRelayCleanup();

    @Override
    public void addInterceptors(InterceptorRegistry registry) {
        registry.addInterceptor(cleanup)
            .addPathPatterns("/v1", "/v1/**", "/openai", "/openai/**", "/jobs", "/jobs/**");
    }

    @Override
    public void configureAsyncSupport(AsyncSupportConfigurer configurer) {
        configurer.registerCallableInterceptors(cleanup);
    }

    /** Spend freshness must not depend on unrelated maintenance jobs completing. */
    @Bean(defaultCandidate = false, destroyMethod = "shutdown")
    public ThreadPoolTaskScheduler providerSpendScheduler() {
        ThreadPoolTaskScheduler scheduler = new ThreadPoolTaskScheduler();
        scheduler.setPoolSize(1);
        scheduler.setThreadNamePrefix("provider-spend-");
        return scheduler;
    }
    /** Cancel stale agent streams independently of gateway accounting refresh. */
    @Bean(defaultCandidate = false, destroyMethod = "shutdown")
    public ThreadPoolTaskScheduler agentInferenceRelayScheduler() {
        ThreadPoolTaskScheduler scheduler = new ThreadPoolTaskScheduler();
        scheduler.setPoolSize(1);
        scheduler.setThreadNamePrefix("agent-inference-relay-");
        return scheduler;
    }
}
