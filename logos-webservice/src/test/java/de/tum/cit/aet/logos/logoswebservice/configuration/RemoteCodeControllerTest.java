package de.tum.cit.aet.logos.logoswebservice.configuration;

import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.boot.webmvc.test.autoconfigure.AutoConfigureMockMvc;
import org.springframework.context.annotation.Import;
import org.springframework.security.oauth2.jwt.JwtDecoder;
import org.springframework.test.context.TestPropertySource;
import org.springframework.test.context.bean.override.mockito.MockitoBean;
import org.springframework.test.context.jdbc.Sql;
import org.springframework.test.web.servlet.MockMvc;

import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.jsonPath;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

import de.tum.cit.aet.logos.logoswebservice.TestContainersConfig;
import de.tum.cit.aet.logos.logoswebservice.TestJwt;
import de.tum.cit.aet.logos.logoswebservice.orchestrator.OrchestratorNotificationService;

@SpringBootTest
@AutoConfigureMockMvc
@Import(TestContainersConfig.class)
@TestPropertySource(properties = {
    "spring.liquibase.enabled=true",
    "spring.liquibase.change-log=classpath:liquibase/changelog/master.xml",
    "logos.auth.roles.logos-admin=itg-admin",
    "logos.auth.roles.app-admin=chair-member",
    "logos.auth.sync-debounce-minutes=5"
})
@Sql(scripts = {"/sql/seed-identity.sql"}, executionPhase = Sql.ExecutionPhase.BEFORE_TEST_METHOD)
@Sql(statements = "DELETE FROM remote_code_rejection", executionPhase = Sql.ExecutionPhase.AFTER_TEST_METHOD)
@Sql(scripts = {"/sql/cleanup-identity.sql"}, executionPhase = Sql.ExecutionPhase.AFTER_TEST_METHOD)
class RemoteCodeControllerTest {

    private static final String COMMIT = "a".repeat(40);
    private static final String NEWER = "b".repeat(40);

    @Autowired MockMvc mvc;
    @MockitoBean JwtDecoder jwtDecoder;
    @MockitoBean OrchestratorNotificationService orchestrator;

    private void reject(String model, String commit) throws Exception {
        mvc.perform(post("/logosdb/remote_code/reject")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"model_name\":\"" + model + "\",\"commit\":\"" + commit + "\"}"))
           .andExpect(status().isOk());
    }

    @Test
    void aModelWithoutRejectionAnswersNull() throws Exception {
        mvc.perform(post("/logosdb/remote_code/rejection")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"model_name\":\"acme/custom\"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.commit").value((Object) null));
    }

    @Test
    void aRejectedCommitIsRememberedAndAnotherOneReplacesIt() throws Exception {
        reject("acme/custom", COMMIT);
        mvc.perform(post("/logosdb/remote_code/rejection")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"model_name\":\"acme/custom\"}"))
           .andExpect(jsonPath("$.commit").value(COMMIT));

        reject("acme/custom", NEWER);
        mvc.perform(post("/logosdb/remote_code/rejection")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"model_name\":\"acme/custom\"}"))
           .andExpect(jsonPath("$.commit").value(NEWER));
    }

    @Test
    void onlyAFullCommitHashCanBeRejected() throws Exception {
        for (String commit : new String[] {"main", "abc123", "A".repeat(40)}) {
            mvc.perform(post("/logosdb/remote_code/reject")
                    .with(TestJwt.logosAdmin())
                    .contentType("application/json")
                    .content("{\"model_name\":\"acme/custom\",\"commit\":\"" + commit + "\"}"))
               .andExpect(status().isBadRequest());
        }
    }

    @Test
    void onlyLogosAdminsDecide() throws Exception {
        mvc.perform(post("/logosdb/remote_code/reject")
                .with(TestJwt.adminUser())
                .contentType("application/json")
                .content("{\"model_name\":\"acme/custom\",\"commit\":\"" + COMMIT + "\"}"))
           .andExpect(status().isForbidden());
    }
}
