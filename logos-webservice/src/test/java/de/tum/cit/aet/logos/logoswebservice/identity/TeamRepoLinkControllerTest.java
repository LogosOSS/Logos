package de.tum.cit.aet.logos.logoswebservice.identity;

import static org.hamcrest.Matchers.containsString;
import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.delete;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.patch;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.put;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.jsonPath;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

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
import org.springframework.test.web.servlet.MvcResult;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;

import de.tum.cit.aet.logos.logoswebservice.TestContainersConfig;
import de.tum.cit.aet.logos.logoswebservice.TestJwt;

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
@Sql(scripts = {"/sql/seed-identity.sql", "/sql/seed-configuration.sql"},
     executionPhase = Sql.ExecutionPhase.BEFORE_TEST_METHOD)
@Sql(scripts = {"/sql/cleanup-configuration.sql", "/sql/cleanup-identity.sql"},
     executionPhase = Sql.ExecutionPhase.AFTER_TEST_METHOD)
class TeamRepoLinkControllerTest {

    @Autowired MockMvc mvc;
    @MockitoBean JwtDecoder jwtDecoder;

    private final ObjectMapper mapper = new ObjectMapper();

    @Test
    void list_requiresAppAdminOrAbove() throws Exception {
        mvc.perform(get("/admin/teams/2001/repositories").with(TestJwt.testUser()))
           .andExpect(status().isForbidden());
    }

    @Test
    void list_forbiddenForNonOwnerAppAdmin() throws Exception {
        // adminuser owns team 2001; creating another team they do not own is
        // awkward here, so use logos admin to create a second team and then
        // hit it as adminuser (owner of 2001 only).
        MvcResult created = mvc.perform(post("/teams")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"name\":\"repo-link-foreign\",\"privacy_scope\":\"LOCAL\",\"owner_ids\":[1003]}"))
           .andExpect(status().isOk())
           .andReturn();
        int foreignTeamId = mapper.readTree(created.getResponse().getContentAsString()).get("id").asInt();

        mvc.perform(get("/admin/teams/" + foreignTeamId + "/repositories")
                .with(TestJwt.adminUser()))
           .andExpect(status().isForbidden());

        mvc.perform(delete("/teams/" + foreignTeamId).with(TestJwt.logosAdmin()))
           .andExpect(status().isOk());
    }

    @Test
    void crud_logosAdminFullCycle() throws Exception {
        mvc.perform(get("/admin/teams/2001/repositories").with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$").isArray())
           .andExpect(jsonPath("$.length()").value(0));

        MvcResult created = mvc.perform(post("/admin/teams/2001/repositories")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("""
                    {
                      "repo_url": "https://github.com/ls1intum/edutelligence.git",
                      "branch": "main",
                      "paths": ["logos/logos-ui", "logos/logos-agent"]
                    }
                    """))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.repo_slug").value("ls1intum/edutelligence"))
           .andExpect(jsonPath("$.branch").value("main"))
           .andExpect(jsonPath("$.paths[0]").value("logos/logos-ui"))
           .andExpect(jsonPath("$.paths[1]").value("logos/logos-agent"))
           .andReturn();

        JsonNode link = mapper.readTree(created.getResponse().getContentAsString());
        int linkId = link.get("id").asInt();

        mvc.perform(post("/admin/teams/2001/repositories")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"repo_url\":\"git@github.com:ls1intum/edutelligence.git\"}"))
           .andExpect(status().isConflict());

        mvc.perform(patch("/admin/teams/2001/repositories/" + linkId)
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"branch\":\"develop\",\"paths\":[\"logos\"]}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.branch").value("develop"))
           .andExpect(jsonPath("$.paths[0]").value("logos"));

        mvc.perform(delete("/admin/teams/2001/repositories/" + linkId)
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.message").value("Repository link deleted"));

        mvc.perform(get("/admin/teams/2001/repositories").with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.length()").value(0));
    }

    @Test
    void create_ownerAppAdminSucceeds() throws Exception {
        mvc.perform(post("/admin/teams/2001/repositories")
                .with(TestJwt.adminUser())
                .contentType("application/json")
                .content("{\"repo_url\":\"https://github.com/ls1intum/Artemis\"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.repo_slug").value("ls1intum/artemis"));
    }

    @Test
    void codingAgent_isOptInAndKeepsSettingsAcrossPartialUpdates() throws Exception {
        MvcResult created = mvc.perform(post("/admin/teams/2001/repositories")
                .with(TestJwt.adminUser()).contentType("application/json")
                .content("{\"repo_url\":\"https://github.com/team/project\"}"))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.agent_enabled").value(false))
            .andReturn();
        int id = mapper.readTree(created.getResponse().getContentAsString()).get("id").asInt();
        String url = "/admin/teams/2001/repositories/" + id;
        mvc.perform(patch(url).with(TestJwt.adminUser()).contentType("application/json")
                .content("{\"agent_enabled\":true}"))
            .andExpect(status().isBadRequest());
        mvc.perform(patch(url).with(TestJwt.adminUser()).contentType("application/json")
                .content("""
                    {"agent_enabled":true,"verification_command":"make check",
                     "agent_instructions":"Use the Makefile"}
                    """))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.agent_enabled").value(true))
            .andExpect(jsonPath("$.verification_command").value("make check"))
            .andExpect(jsonPath("$.agent_instructions").value("Use the Makefile"));
        mvc.perform(patch(url).with(TestJwt.adminUser()).contentType("application/json")
                .content("{\"branch\":\"develop\"}"))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.agent_enabled").value(true))
            .andExpect(jsonPath("$.verification_command").value("make check"));
        mvc.perform(patch(url).with(TestJwt.adminUser()).contentType("application/json")
                .content("{\"verification_command\":\"\"}"))
            .andExpect(status().isBadRequest());
        mvc.perform(patch(url).with(TestJwt.adminUser()).contentType("application/json")
                .content("{\"agent_enabled\":false,\"verification_command\":\"\"}"))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.agent_enabled").value(false));
    }

    @Test
    void sandboxPermissions_defaultToNoNetworkAndNoComments() throws Exception {
        mvc.perform(post("/admin/teams/2001/repositories")
                .with(TestJwt.adminUser()).contentType("application/json")
                .content("{\"repo_url\":\"https://github.com/team/sandbox-defaults\"}"))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.agent_egress_hosts").isArray())
            .andExpect(jsonPath("$.agent_egress_hosts.length()").value(0))
            .andExpect(jsonPath("$.agent_egress_unrestricted").value(false))
            .andExpect(jsonPath("$.agent_may_comment").value(false));
    }

    @Test
    void unrestrictedEgress_isAnExplicitLogosAdminOptInThatDoesNotFollowARepositoryChange() throws Exception {
        MvcResult created = mvc.perform(post("/admin/teams/2001/repositories")
                .with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"repo_url\":\"https://github.com/team/open-network\",\"agent_egress_unrestricted\":true}"))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.agent_egress_unrestricted").value(true))
            .andReturn();
        int id = mapper.readTree(created.getResponse().getContentAsString()).get("id").asInt();
        String url = "/admin/teams/2001/repositories/" + id;

        mvc.perform(patch(url).with(TestJwt.adminUser()).contentType("application/json")
                .content("{\"agent_egress_unrestricted\":false}"))
            .andExpect(status().isForbidden())
            .andExpect(jsonPath("$.detail")
                .value("Only Logos admins can change agent network access and comment permissions"));
        mvc.perform(get("/admin/teams/2001/repositories").with(TestJwt.adminUser()))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$[?(@.id == " + id + ")].agent_egress_unrestricted").value(true));

        mvc.perform(patch(url).with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"repo_url\":\"https://github.com/team/open-network-moved\",\"agent_egress_unrestricted\":true}"))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.agent_egress_unrestricted").value(false));

        mvc.perform(patch(url).with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"agent_egress_unrestricted\":true}"))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.agent_egress_unrestricted").value(true));
        mvc.perform(patch(url).with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"agent_egress_unrestricted\":false}"))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.agent_egress_unrestricted").value(false));
    }

    @Test
    void sandboxPermissions_logosAdminSetsThemOnCreateAndUpdate() throws Exception {
        MvcResult created = mvc.perform(post("/admin/teams/2001/repositories")
                .with(TestJwt.logosAdmin()).contentType("application/json")
                .content("""
                    {"repo_url":"https://github.com/team/sandbox",
                     "agent_egress_hosts":[" GitHub.com ","*.githubusercontent.com","","github.com"],
                     "agent_may_comment":true}
                    """))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.agent_egress_hosts.length()").value(2))
            .andExpect(jsonPath("$.agent_egress_hosts[0]").value("github.com"))
            .andExpect(jsonPath("$.agent_egress_hosts[1]").value("*.githubusercontent.com"))
            .andExpect(jsonPath("$.agent_may_comment").value(true))
            .andReturn();
        int id = mapper.readTree(created.getResponse().getContentAsString()).get("id").asInt();
        String url = "/admin/teams/2001/repositories/" + id;

        mvc.perform(patch(url).with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"agent_egress_hosts\":[\"lakecache.blob.core.windows.net\"],\"agent_may_comment\":false}"))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.agent_egress_hosts.length()").value(1))
            .andExpect(jsonPath("$.agent_egress_hosts[0]").value("lakecache.blob.core.windows.net"))
            .andExpect(jsonPath("$.agent_may_comment").value(false));

        mvc.perform(get("/admin/teams/2001/repositories").with(TestJwt.adminUser()))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$[0].agent_egress_hosts[0]").value("lakecache.blob.core.windows.net"))
            .andExpect(jsonPath("$[0].agent_may_comment").value(false));

        mvc.perform(patch(url).with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"agent_egress_hosts\":[]}"))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.agent_egress_hosts.length()").value(0));
    }

    @Test
    void sandboxPermissions_teamOwnerCannotChangeThem() throws Exception {
        mvc.perform(post("/admin/teams/2001/repositories")
                .with(TestJwt.adminUser()).contentType("application/json")
                .content("{\"repo_url\":\"https://github.com/team/owner-create\",\"agent_may_comment\":false}"))
            .andExpect(status().isForbidden())
            .andExpect(jsonPath("$.detail")
                .value("Only Logos admins can change agent network access and comment permissions"));

        MvcResult created = mvc.perform(post("/admin/teams/2001/repositories")
                .with(TestJwt.logosAdmin()).contentType("application/json")
                .content("""
                    {"repo_url":"https://github.com/team/owner-update",
                     "agent_egress_hosts":["github.com"],"agent_may_comment":true}
                    """))
            .andExpect(status().isOk())
            .andReturn();
        int id = mapper.readTree(created.getResponse().getContentAsString()).get("id").asInt();
        String url = "/admin/teams/2001/repositories/" + id;

        mvc.perform(patch(url).with(TestJwt.adminUser()).contentType("application/json")
                .content("{\"agent_egress_hosts\":[\"example.com\"]}"))
            .andExpect(status().isForbidden())
            .andExpect(jsonPath("$.detail")
                .value("Only Logos admins can change agent network access and comment permissions"));
        mvc.perform(patch(url).with(TestJwt.adminUser()).contentType("application/json")
                .content("{\"agent_may_comment\":false}"))
            .andExpect(status().isForbidden());

        mvc.perform(patch(url).with(TestJwt.adminUser()).contentType("application/json")
                .content("""
                    {"branch":"develop","agent_enabled":true,"verification_command":"make check"}
                    """))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.branch").value("develop"))
            .andExpect(jsonPath("$.agent_enabled").value(true))
            .andExpect(jsonPath("$.agent_egress_hosts[0]").value("github.com"))
            .andExpect(jsonPath("$.agent_may_comment").value(true));

        // Pointing the link at another repository drops what was granted for this one.
        mvc.perform(patch(url).with(TestJwt.adminUser()).contentType("application/json")
                .content("{\"repo_url\":\"https://github.com/team/another-repository\"}"))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.agent_egress_hosts.length()").value(0))
            .andExpect(jsonPath("$.agent_may_comment").value(false));
    }

    @Test
    void sandboxPermissions_doNotFollowARepositoryChangeEvenWhenTheDialogResendsThem() throws Exception {
        MvcResult created = mvc.perform(post("/admin/teams/2001/repositories")
                .with(TestJwt.logosAdmin()).contentType("application/json")
                .content("""
                    {"repo_url":"https://github.com/team/granted-first",
                     "agent_egress_hosts":["github.com"],"agent_may_comment":true}
                    """))
            .andExpect(status().isOk())
            .andReturn();
        int id = mapper.readTree(created.getResponse().getContentAsString()).get("id").asInt();
        String url = "/admin/teams/2001/repositories/" + id;

        // The full payload the Logos admin edit dialog sends: a new URL plus
        // the permissions it currently shows.
        mvc.perform(patch(url).with(TestJwt.logosAdmin()).contentType("application/json")
                .content("""
                    {"repo_url":"https://github.com/team/moved-elsewhere","branch":"main","paths":[],
                     "agent_enabled":false,"agent_instructions":"","verification_command":"",
                     "agent_egress_hosts":["github.com"],"agent_may_comment":true}
                    """))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.repo_slug").value("team/moved-elsewhere"))
            .andExpect(jsonPath("$.agent_egress_hosts.length()").value(0))
            .andExpect(jsonPath("$.agent_may_comment").value(false));

        // A separate grant for the new repository applies.
        mvc.perform(patch(url).with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"agent_egress_hosts\":[\"github.com\"],\"agent_may_comment\":true}"))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.agent_egress_hosts[0]").value("github.com"))
            .andExpect(jsonPath("$.agent_may_comment").value(true));
    }

    @Test
    void sandboxPermissions_rejectsInvalidHostsWithTheEntry() throws Exception {
        MvcResult created = mvc.perform(post("/admin/teams/2001/repositories")
                .with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"repo_url\":\"https://github.com/team/invalid-hosts\"}"))
            .andExpect(status().isOk())
            .andReturn();
        int id = mapper.readTree(created.getResponse().getContentAsString()).get("id").asInt();
        String url = "/admin/teams/2001/repositories/" + id;

        mvc.perform(patch(url).with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"agent_egress_hosts\":[\"github.com\",\"https://evil.example\"]}"))
            .andExpect(status().isBadRequest())
            .andExpect(jsonPath("$.detail", containsString("https://evil.example")));
        mvc.perform(post("/admin/teams/2001/repositories")
                .with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"repo_url\":\"https://github.com/team/bad-wildcard\",\"agent_egress_hosts\":[\"*.com\"]}"))
            .andExpect(status().isBadRequest())
            .andExpect(jsonPath("$.detail", containsString("*.com")));

        mvc.perform(get("/admin/teams/2001/repositories").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk())
            .andExpect(jsonPath("$.length()").value(1))
            .andExpect(jsonPath("$[0].agent_egress_hosts.length()").value(0));
    }

    @Test
    void create_rejectsCaseVariantDuplicate() throws Exception {
        mvc.perform(post("/admin/teams/2001/repositories")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"repo_url\":\"https://github.com/ls1intum/Artemis\"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.repo_slug").value("ls1intum/artemis"));

        mvc.perform(post("/admin/teams/2001/repositories")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"repo_url\":\"https://github.com/LS1INTUM/artemis.git\"}"))
           .andExpect(status().isConflict())
           .andExpect(jsonPath("$.detail", containsString("ls1intum/artemis")));
    }

    @Test
    void update_clearsPathFiltersWithEmptyArray() throws Exception {
        MvcResult created = mvc.perform(post("/admin/teams/2001/repositories")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("""
                    {
                      "repo_url": "https://github.com/ls1intum/path-clear",
                      "paths": ["logos"]
                    }
                    """))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.paths[0]").value("logos"))
           .andReturn();
        int linkId = mapper.readTree(created.getResponse().getContentAsString()).get("id").asInt();

        mvc.perform(patch("/admin/teams/2001/repositories/" + linkId)
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"paths\":[]}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.paths").value(org.hamcrest.Matchers.nullValue()));
    }

    @Autowired
    org.springframework.jdbc.core.JdbcTemplate jdbc;

    @Test
    void update_slugChangeInvalidatesPriorAnalyses() throws Exception {
        MvcResult created = mvc.perform(post("/admin/teams/2001/repositories")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"repo_url\":\"https://github.com/ls1intum/old-repo\"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.repo_slug").value("ls1intum/old-repo"))
           .andReturn();
        int linkId = mapper.readTree(created.getResponse().getContentAsString()).get("id").asInt();

        jdbc.update("""
            INSERT INTO ai_workflow_analyses
                (team_id, team_repository_id, commit_sha, status, source, finished_at)
            VALUES (2001, ?, 'abc', 'succeeded', 'heuristic', now())
            """, linkId);
        org.assertj.core.api.Assertions.assertThat(
            jdbc.queryForObject(
                "SELECT count(*) FROM ai_workflow_analyses WHERE team_repository_id = ?",
                Integer.class, linkId)).isEqualTo(1);

        mvc.perform(patch("/admin/teams/2001/repositories/" + linkId)
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"repo_url\":\"https://github.com/ls1intum/new-repo\"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.repo_slug").value("ls1intum/new-repo"));

        org.assertj.core.api.Assertions.assertThat(
            jdbc.queryForObject(
                "SELECT count(*) FROM ai_workflow_analyses WHERE team_repository_id = ?",
                Integer.class, linkId)).isZero();
    }

    @Test
    void setRecommendationModel_storesAndClearsTheModel() throws Exception {
        MvcResult created = mvc.perform(post("/admin/teams/2001/repositories")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"repo_url\":\"https://github.com/ls1intum/model-pick\"}"))
           .andExpect(status().isOk())
           .andReturn();
        int linkId = mapper.readTree(created.getResponse().getContentAsString()).get("id").asInt();
        Integer analysisId = jdbc.queryForObject("""
            INSERT INTO ai_workflow_analyses
                (team_id, team_repository_id, commit_sha, status, source, finished_at)
            VALUES (2001, ?, 'abc', 'succeeded', 'agent', now())
            RETURNING id
            """, Integer.class, linkId);
        Integer recId = jdbc.queryForObject("""
            INSERT INTO ai_llm_call_recommendations
                (analysis_id, team_id, file_path, recommended_slo)
            VALUES (?, 2001, 'app/chat.py', 'ux-critical')
            RETURNING id
            """, Integer.class, analysisId);

        mvc.perform(put("/admin/teams/2001/recommendations/" + recId + "/model")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"model\":\"  openai/gpt-oss-120b \"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.detected_model").value("openai/gpt-oss-120b"))
           .andExpect(jsonPath("$.model_set_by_owner").value(true))
           .andExpect(jsonPath("$.review_status").value("pending"));

        // A review keeps the model; both write paths go through the same row lock.
        mvc.perform(post("/admin/teams/2001/recommendations/" + recId + "/review")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"action\":\"accept\"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.review_status").value("accepted"))
           .andExpect(jsonPath("$.detected_model").value("openai/gpt-oss-120b"));

        mvc.perform(put("/admin/teams/2001/recommendations/" + recId + "/model")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"model\":\"\"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.detected_model").doesNotExist());

        mvc.perform(put("/admin/teams/2001/recommendations/999999/model")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"model\":\"x\"}"))
           .andExpect(status().isNotFound());

        mvc.perform(put("/admin/teams/2001/recommendations/" + recId + "/model")
                .with(TestJwt.testUser())
                .contentType("application/json")
                .content("{\"model\":\"x\"}"))
           .andExpect(status().isForbidden());
    }

    @Test
    void setWorkflowDiagram_storesOwnerEditAndProposalReview() throws Exception {
        MvcResult created = mvc.perform(post("/admin/teams/2001/repositories")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"repo_url\":\"https://github.com/ls1intum/diagram-edit\"}"))
           .andExpect(status().isOk())
           .andReturn();
        int linkId = mapper.readTree(created.getResponse().getContentAsString()).get("id").asInt();
        Integer analysisId = jdbc.queryForObject("""
            INSERT INTO ai_workflow_analyses
                (team_id, team_repository_id, commit_sha, status, source, finished_at)
            VALUES (2001, ?, 'abc', 'succeeded', 'agent', now())
            RETURNING id
            """, Integer.class, linkId);
        Integer workflowId = jdbc.queryForObject("""
            INSERT INTO ai_workflows
                (analysis_id, name, trigger_summary, diagram_mermaid, sort_order)
            VALUES (?, 'chat', 'user message', 'flowchart TD\n  A-->B', 0)
            RETURNING id
            """, Integer.class, analysisId);

        mvc.perform(put("/admin/teams/2001/workflows/" + workflowId + "/diagram")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"diagram_mermaid\":\"flowchart TD\\n  Owner-->Edit\"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.diagram_mermaid").value("flowchart TD\n  Owner-->Edit"))
           .andExpect(jsonPath("$.diagram_set_by_owner").value(true))
           .andExpect(jsonPath("$.proposed_diagram_mermaid").doesNotExist());

        jdbc.update("""
            UPDATE ai_workflows
               SET proposed_diagram_mermaid = 'flowchart TD\n  Agent-->New'
             WHERE id = ?
            """, workflowId);

        mvc.perform(post("/admin/teams/2001/workflows/" + workflowId + "/diagram/proposal")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"action\":\"accept\"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.diagram_mermaid").value("flowchart TD\n  Agent-->New"))
           .andExpect(jsonPath("$.diagram_set_by_owner").value(false))
           .andExpect(jsonPath("$.proposed_diagram_mermaid").doesNotExist());

        mvc.perform(put("/admin/teams/2001/workflows/" + workflowId + "/diagram")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"diagram_mermaid\":\"flowchart TD\\n  Owner-->Again\"}"))
           .andExpect(status().isOk());
        jdbc.update("""
            UPDATE ai_workflows
               SET proposed_diagram_mermaid = 'flowchart TD\n  Agent-->Other'
             WHERE id = ?
            """, workflowId);
        mvc.perform(post("/admin/teams/2001/workflows/" + workflowId + "/diagram/proposal")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"action\":\"dismiss\"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.diagram_mermaid").value("flowchart TD\n  Owner-->Again"))
           .andExpect(jsonPath("$.diagram_set_by_owner").value(true))
           .andExpect(jsonPath("$.proposed_diagram_mermaid").doesNotExist());
        // Keep mine is remembered so the next ingest does not re-propose it.
        assertEquals("flowchart TD\n  Agent-->Other", jdbc.queryForObject(
            "SELECT dismissed_diagram_mermaid FROM ai_workflows WHERE id = ?", String.class, workflowId));

        mvc.perform(put("/admin/teams/2001/workflows/999999/diagram")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"diagram_mermaid\":\"flowchart TD\\n  A\"}"))
           .andExpect(status().isNotFound());

        mvc.perform(put("/admin/teams/2001/workflows/" + workflowId + "/diagram")
                .with(TestJwt.testUser())
                .contentType("application/json")
                .content("{\"diagram_mermaid\":\"flowchart TD\\n  A\"}"))
           .andExpect(status().isForbidden());
    }

    @Test
    void review_noApiKeyLeavesThePreviouslyLinkedKeyAlone() throws Exception {
        MvcResult created = mvc.perform(post("/admin/teams/2001/repositories")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"repo_url\":\"https://github.com/ls1intum/no-key\"}"))
           .andExpect(status().isOk())
           .andReturn();
        int linkId = mapper.readTree(created.getResponse().getContentAsString()).get("id").asInt();
        Integer analysisId = jdbc.queryForObject("""
            INSERT INTO ai_workflow_analyses
                (team_id, team_repository_id, commit_sha, status, source, finished_at)
            VALUES (2001, ?, 'abc', 'succeeded', 'agent', now())
            RETURNING id
            """, Integer.class, linkId);
        Integer recId = jdbc.queryForObject("""
            INSERT INTO ai_llm_call_recommendations
                (analysis_id, team_id, file_path, recommended_slo, api_key_id)
            VALUES (?, 2001, 'app/batch.py', 'ux-background', 3001)
            RETURNING id
            """, Integer.class, analysisId);

        mvc.perform(post("/admin/teams/2001/recommendations/" + recId + "/review")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"action\":\"accept\",\"no_api_key\":true}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.review_status").value("accepted"))
           .andExpect(jsonPath("$.api_key_id").doesNotExist());
    }

    @Test
    void queueAgentAnalysis_refusesASecondWhileOneIsInFlight() throws Exception {
        MvcResult created = mvc.perform(post("/admin/teams/2001/repositories")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"repo_url\":\"https://github.com/ls1intum/twice\"}"))
           .andExpect(status().isOk())
           .andReturn();
        int linkId = mapper.readTree(created.getResponse().getContentAsString()).get("id").asInt();

        mvc.perform(post("/admin/teams/2001/repositories/" + linkId + "/analyze/agent")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.status").value("queued"));
        mvc.perform(post("/admin/teams/2001/repositories/" + linkId + "/analyze/agent")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isConflict())
           .andExpect(jsonPath("$.detail", containsString("already queued or running")));
    }

    @Test
    void allWorkflowAnalysisProducersPinTheInferenceSelectionAtQueueTime() throws Exception {
        String base = "/admin/teams/2001/repositories";
        int legacyId = createAnalysisLink(base, "pin-legacy");
        int localId = createAnalysisLink(base, "pin-local");
        int cloudId = createAnalysisLink(base, "pin-cloud");
        int manualCloudId = createAnalysisLink(base, "pin-manual-cloud");
        String confirmedBase = "https://logs.example/v1";
        assertEquals(0, jdbc.queryForObject("SELECT COUNT(*) FROM agent_inference_settings", Integer.class));
        try {
            queueManualAnalysis(base, legacyId);
            assertAnalysisPin(legacyId, null, null, null, null, false);
            jdbc.update("INSERT INTO agent_inference_settings (id, mode, model, updated_by) VALUES (1, 'local', 'local-exact', 'test')");
            queueManualAnalysis(base, localId);
            assertAnalysisPin(localId, "local-exact", null, null, null, false);
            jdbc.update("""
                UPDATE agent_inference_settings SET mode='cloud', model='remote-exact', provider_id=71,
                    model_id=72, provider_base_url=? WHERE id=1
                """, confirmedBase);
            queueManualAnalysis(base, manualCloudId);
            assertAnalysisPin(manualCloudId, "remote-exact", 71, 72, confirmedBase, false);
            mvc.perform(post("/admin/repositories/analyze").with(TestJwt.logosAdmin())).andExpect(status().isOk());
            assertAnalysisPin(cloudId, "remote-exact", 71, 72, confirmedBase, true);

            jdbc.update("""
                UPDATE agent_inference_settings SET mode='local', model=NULL, provider_id=NULL,
                    model_id=NULL, provider_base_url=NULL WHERE id=1
                """);
            assertAnalysisPin(legacyId, null, null, null, null, false);
            assertAnalysisPin(localId, "local-exact", null, null, null, false);
            assertAnalysisPin(cloudId, "remote-exact", 71, 72, confirmedBase, true);
        } finally {
            jdbc.update("DELETE FROM agent_inference_settings WHERE id=1");
        }
    }

    private int createAnalysisLink(String base, String repo) throws Exception {
        var created = mvc.perform(post(base).with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"repo_url\":\"https://github.com/example/" + repo + "\"}"))
            .andExpect(status().isOk()).andReturn();
        return mapper.readTree(created.getResponse().getContentAsString()).get("id").asInt();
    }

    private void queueManualAnalysis(String base, int id) throws Exception {
        mvc.perform(post(base + "/" + id + "/analyze/agent").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk()).andExpect(jsonPath("$.status").value("queued"));
    }

    private void assertAnalysisPin(int linkId, String model, Integer providerId, Integer modelId,
            String baseUrl, boolean automatic) {
        var row = jdbc.queryForMap("""
            SELECT s.model, s.inference_provider_id, s.inference_model_id, s.inference_base_url,
                   s.no_push, s.trigger_kind, a.automatically_queued
              FROM agent_sessions s JOIN ai_workflow_analyses a ON a.agent_session_id = s.id
             WHERE s.team_repository_id = ?
            """, linkId);
        assertEquals(model, row.get("model"));
        assertEquals(providerId, row.get("inference_provider_id"));
        assertEquals(modelId, row.get("inference_model_id"));
        assertEquals(baseUrl, row.get("inference_base_url"));
        assertEquals(true, row.get("no_push"));
        assertEquals("analysis", row.get("trigger_kind"));
        assertEquals(automatic, row.get("automatically_queued"));
    }

    @Test
    void analyzeAll_queuesEveryLinkOnceAndIsLogosAdminOnly() throws Exception {
        for (String repo : new String[] {"all-a", "all-b"}) {
            mvc.perform(post("/admin/teams/2001/repositories")
                    .with(TestJwt.logosAdmin())
                    .contentType("application/json")
                    .content("{\"repo_url\":\"https://github.com/ls1intum/" + repo + "\"}"))
               .andExpect(status().isOk());
        }
        int links = jdbc.queryForObject("SELECT count(*) FROM team_repositories", Integer.class);

        mvc.perform(post("/admin/repositories/analyze").with(TestJwt.adminUser()))
           .andExpect(status().isForbidden());
        mvc.perform(post("/admin/repositories/analyze").with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.queued").value(links))
           .andExpect(jsonPath("$.already_in_flight").value(0));
        mvc.perform(post("/admin/repositories/analyze").with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.queued").value(0))
           .andExpect(jsonPath("$.already_in_flight").value(links));
    }

    @Test
    void manualAndBulkQueueingShareOneRepositorySlot() throws Exception {
        String base = "/admin/teams/2001/repositories";
        var created = mvc.perform(post(base).with(TestJwt.logosAdmin()).contentType("application/json")
                .content("{\"repo_url\":\"https://github.com/example/queue-race\"}"))
            .andExpect(status().isOk()).andReturn();
        int id = mapper.readTree(created.getResponse().getContentAsString()).get("id").asInt();
        var ready = new java.util.concurrent.CyclicBarrier(2);
        try (var executor = java.util.concurrent.Executors.newFixedThreadPool(2)) {
            var manual = executor.submit(() -> {
                ready.await(5, java.util.concurrent.TimeUnit.SECONDS);
                return mvc.perform(post(base + "/" + id + "/analyze/agent").with(TestJwt.logosAdmin()))
                    .andReturn().getResponse().getStatus();
            });
            var bulk = executor.submit(() -> {
                ready.await(5, java.util.concurrent.TimeUnit.SECONDS);
                return mvc.perform(post("/admin/repositories/analyze").with(TestJwt.logosAdmin()))
                    .andReturn().getResponse().getStatus();
            });
            org.assertj.core.api.Assertions.assertThat(manual.get(10, java.util.concurrent.TimeUnit.SECONDS))
                .isIn(200, 409);
            assertEquals(200, bulk.get(10, java.util.concurrent.TimeUnit.SECONDS));
        }
        assertEquals(1, jdbc.queryForObject("SELECT count(*) FROM ai_workflow_analyses WHERE team_repository_id = ?",
            Integer.class, id));
        assertEquals(1, jdbc.queryForObject("SELECT count(*) FROM agent_sessions WHERE team_repository_id = ?",
            Integer.class, id));
    }

    @Test
    void ownerOptOutSkipsBulkAndCancelsOnlyQueuedAutomaticAnalysis() throws Exception {
        String base = "/admin/teams/2001/repositories";
        MvcResult result = mvc.perform(post(base).with(TestJwt.adminUser()).contentType("application/json")
                .content("{\"repo_url\":\"https://github.com/example/analysis-choice\"}"))
            .andExpect(status().isOk()).andExpect(jsonPath("$.automatic_workflow_analysis").value(true)).andReturn();
        int id = mapper.readTree(result.getResponse().getContentAsString()).get("id").asInt();
        String link = base + "/" + id;
        String disabled = "{\"automatic_workflow_analysis\":false}";
        mvc.perform(post("/admin/repositories/analyze").with(TestJwt.logosAdmin())).andExpect(status().isOk());
        mvc.perform(patch(link).with(TestJwt.adminUser()).contentType("application/json").content(disabled))
            .andExpect(status().isOk()).andExpect(jsonPath("$.automatic_workflow_analysis").value(false));
        assertEquals("cancelled", jdbc.queryForObject("SELECT status FROM agent_sessions WHERE team_repository_id = ?",
            String.class, id));
        assertEquals("skipped", jdbc.queryForObject("SELECT status FROM ai_workflow_analyses WHERE team_repository_id = ?",
            String.class, id));
        mvc.perform(post("/admin/repositories/analyze").with(TestJwt.logosAdmin()))
            .andExpect(status().isOk()).andExpect(jsonPath("$.queued").value(0)).andExpect(jsonPath("$.skipped").value(1));
        mvc.perform(post(link + "/analyze/agent").with(TestJwt.adminUser()))
            .andExpect(status().isOk()).andExpect(jsonPath("$.status").value("queued"));
        mvc.perform(patch(link).with(TestJwt.adminUser()).contentType("application/json").content(disabled))
            .andExpect(status().isOk());
        assertEquals(1, jdbc.queryForObject("SELECT count(*) FROM agent_sessions WHERE team_repository_id = ? AND status = 'queued'",
            Integer.class, id));
    }

    @Test
    void reanalysis_showsTheLastReviewedDecisionAndRefusesEditsToSupersededRows() throws Exception {
        MvcResult created = mvc.perform(post("/admin/teams/2001/repositories")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"repo_url\":\"https://github.com/ls1intum/chain\"}"))
           .andExpect(status().isOk())
           .andReturn();
        int linkId = mapper.readTree(created.getResponse().getContentAsString()).get("id").asInt();
        // A (accepted) <- B (changed proposal, still pending) <- C (latest, pending)
        int[] analyses = new int[3];
        for (int i = 0; i < 3; i++) {
            analyses[i] = jdbc.queryForObject("""
                INSERT INTO ai_workflow_analyses
                    (team_id, team_repository_id, commit_sha, status, source, finished_at)
                VALUES (2001, ?, ?, 'succeeded', 'agent', now() - (? * interval '1 hour'))
                RETURNING id
                """, Integer.class, linkId, "c" + i, 3 - i);
        }
        Integer a = jdbc.queryForObject("""
            INSERT INTO ai_llm_call_recommendations
                (analysis_id, team_id, file_path, recommended_slo, review_status, confirmed_slo, reviewed_at)
            VALUES (?, 2001, 'app/chat.py', 'ux-critical', 'accepted', 'ux-critical', now())
            RETURNING id
            """, Integer.class, analyses[0]);
        Integer b = jdbc.queryForObject("""
            INSERT INTO ai_llm_call_recommendations
                (analysis_id, team_id, file_path, recommended_slo, previous_recommendation_id)
            VALUES (?, 2001, 'app/chat.py', 'ux-background', ?)
            RETURNING id
            """, Integer.class, analyses[1], a);
        Integer c = jdbc.queryForObject("""
            INSERT INTO ai_llm_call_recommendations
                (analysis_id, team_id, file_path, recommended_slo, previous_recommendation_id)
            VALUES (?, 2001, 'app/chat.py', 'ux-high-prio', ?)
            RETURNING id
            """, Integer.class, analyses[2], b);

        mvc.perform(get("/admin/teams/2001/workflows").with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           // Only the latest analysis is up for review, and it shows A's decision.
           .andExpect(jsonPath("$.pending_recommendations[?(@.id == " + b + ")]").isEmpty())
           .andExpect(jsonPath("$.pending_recommendations[?(@.id == " + c + ")].previous.id").value(a))
           .andExpect(jsonPath("$.pending_recommendations[?(@.id == " + c + ")].previous.slo").value("ux-critical"));

        mvc.perform(put("/admin/teams/2001/recommendations/" + b + "/model")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"model\":\"x\"}"))
           .andExpect(status().isConflict());
        mvc.perform(post("/admin/teams/2001/recommendations/" + b + "/review")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"action\":\"accept\"}"))
           .andExpect(status().isConflict());

        jdbc.update("UPDATE ai_llm_call_recommendations SET review_carried_over = TRUE WHERE id = ?", c);
        mvc.perform(post("/admin/teams/2001/recommendations/" + c + "/review")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"action\":\"accept\"}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.review_carried_over").value(false));
    }

    @Test
    void displayedRecommendationsStayEditableWhenAnAnalysisHasNoFinishTime() throws Exception {
        MvcResult created = mvc.perform(post("/admin/teams/2001/repositories")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"repo_url\":\"https://github.com/ls1intum/imported\"}"))
           .andExpect(status().isOk())
           .andReturn();
        int linkId = mapper.readTree(created.getResponse().getContentAsString()).get("id").asInt();
        Integer finished = jdbc.queryForObject("""
            INSERT INTO ai_workflow_analyses (team_id, team_repository_id, commit_sha, status, source, finished_at)
            VALUES (2001, ?, 'done', 'succeeded', 'agent', now()) RETURNING id
            """, Integer.class, linkId);
        // e.g. from an import: succeeded, but no finish time, and a higher id
        jdbc.update("""
            INSERT INTO ai_workflow_analyses (team_id, team_repository_id, commit_sha, status, source)
            VALUES (2001, ?, 'nofinish', 'succeeded', 'agent')
            """, linkId);
        Integer rec = jdbc.queryForObject("""
            INSERT INTO ai_llm_call_recommendations (analysis_id, team_id, file_path, recommended_slo)
            VALUES (?, 2001, 'app/x.py', 'ux-critical') RETURNING id
            """, Integer.class, finished);

        mvc.perform(get("/admin/teams/2001/workflows").with(TestJwt.logosAdmin()))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.pending_recommendations[?(@.id == " + rec + ")]").isNotEmpty());
        mvc.perform(post("/admin/teams/2001/recommendations/" + rec + "/review")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"action\":\"accept\"}"))
           .andExpect(status().isOk());
    }

    @Test
    void review_rejectActionIsRefused() throws Exception {
        mvc.perform(post("/admin/teams/2001/recommendations/1/review")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"action\":\"reject\"}"))
           .andExpect(status().isBadRequest());
    }

    @Test
    void queueing_isRefusedByTheInFlightIndexEvenWithoutThePrecheck() throws Exception {
        MvcResult created = mvc.perform(post("/admin/teams/2001/repositories")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"repo_url\":\"https://github.com/ls1intum/racy\"}"))
           .andExpect(status().isOk())
           .andReturn();
        int linkId = mapper.readTree(created.getResponse().getContentAsString()).get("id").asInt();
        // Another writer (the agent runner's nightly pass) queued one meanwhile.
        jdbc.update("""
            INSERT INTO ai_workflow_analyses (team_id, team_repository_id, status, source, started_at)
            VALUES (2001, ?, 'running', 'agent', now())
            """, linkId);
        int sessionsBefore = jdbc.queryForObject("SELECT count(*) FROM agent_sessions", Integer.class);

        mvc.perform(post("/admin/teams/2001/repositories/" + linkId + "/analyze/agent")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isConflict());
        org.assertj.core.api.Assertions.assertThat(
            jdbc.queryForObject("SELECT count(*) FROM agent_sessions", Integer.class)).isEqualTo(sessionsBefore);
    }

    @Test
    void create_rejectsNonGithubUrl() throws Exception {
        mvc.perform(post("/admin/teams/2001/repositories")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"repo_url\":\"https://gitlab.com/ls1intum/edutelligence\"}"))
           .andExpect(status().isBadRequest())
           .andExpect(jsonPath("$.detail", containsString("GitHub")));
    }

    @Test
    void create_concurrentDuplicateReturnsConflict() throws Exception {
        // Two writers can both pass the precheck; the unique index must still
        // surface as 409 rather than an unhandled 500.
        var ready = new java.util.concurrent.CountDownLatch(2);
        var start = new java.util.concurrent.CountDownLatch(1);
        var outcomes = new java.util.concurrent.ConcurrentLinkedQueue<Integer>();

        Runnable postOnce = () -> {
            try {
                ready.countDown();
                start.await();
                int status = mvc.perform(post("/admin/teams/2001/repositories")
                        .with(TestJwt.logosAdmin())
                        .contentType("application/json")
                        .content("{\"repo_url\":\"https://github.com/ls1intum/race-repo\"}"))
                    .andReturn()
                    .getResponse()
                    .getStatus();
                outcomes.add(status);
            } catch (Exception e) {
                outcomes.add(-1);
            }
        };

        Thread a = new Thread(postOnce);
        Thread b = new Thread(postOnce);
        a.start();
        b.start();
        ready.await();
        start.countDown();
        a.join();
        b.join();

        org.assertj.core.api.Assertions.assertThat(outcomes)
            .containsExactlyInAnyOrder(200, 409);
    }

    @Test
    void delete_cancelsQueuedAnalysisSessionsForLink() throws Exception {
        MvcResult created = mvc.perform(post("/admin/teams/2001/repositories")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"repo_url\":\"https://github.com/acme/unlink-me\"}"))
           .andExpect(status().isOk())
           .andReturn();
        int linkId = mapper.readTree(created.getResponse().getContentAsString()).get("id").asInt();

        Integer workspaceId = jdbc.queryForObject("""
            INSERT INTO agent_workspaces (name, base_branch, volume_name, created_by, ephemeral)
            VALUES ('unlink-cancel-ws', 'main', 'unlink-cancel-vol', 'test', FALSE)
            RETURNING id
            """, Integer.class);
        Integer sessionId = jdbc.queryForObject("""
            INSERT INTO agent_sessions (
                workspace_id, task, status, created_by, open_pull_request, deploy_to_dev,
                screenshot_paths, no_push, team_repository_id, trigger_kind,
                repo_url, repo_slug
            ) VALUES (?, 'analyze', 'queued', 'test', FALSE, FALSE, '[]'::jsonb, TRUE, ?, 'analysis',
                      'https://github.com/acme/unlink-me.git', 'acme/unlink-me')
            RETURNING id
            """, Integer.class, workspaceId, linkId);

        mvc.perform(delete("/admin/teams/2001/repositories/" + linkId)
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk());

        java.util.Map<String, Object> row = jdbc.queryForMap(
            "SELECT status, error, team_repository_id FROM agent_sessions WHERE id = ?", sessionId);
        org.assertj.core.api.Assertions.assertThat(row.get("status")).isEqualTo("cancelled");
        org.assertj.core.api.Assertions.assertThat(row.get("team_repository_id")).isNull();
        org.assertj.core.api.Assertions.assertThat((String) row.get("error"))
            .contains("repository link");
    }

    @Test
    void delete_requestsRunnerCancelForRunningAndPausedAnalysis() throws Exception {
        MvcResult created = mvc.perform(post("/admin/teams/2001/repositories")
                .with(TestJwt.logosAdmin())
                .contentType("application/json")
                .content("{\"repo_url\":\"https://github.com/acme/unlink-active\"}"))
           .andExpect(status().isOk())
           .andReturn();
        int linkId = mapper.readTree(created.getResponse().getContentAsString()).get("id").asInt();

        Integer wsRun = jdbc.queryForObject("""
            INSERT INTO agent_workspaces (name, base_branch, volume_name, created_by, ephemeral)
            VALUES ('unlink-run-ws', 'main', 'unlink-run-vol', 'test', FALSE)
            RETURNING id
            """, Integer.class);
        Integer wsPaused = jdbc.queryForObject("""
            INSERT INTO agent_workspaces (name, base_branch, volume_name, created_by, ephemeral)
            VALUES ('unlink-paused-ws', 'main', 'unlink-paused-vol', 'test', FALSE)
            RETURNING id
            """, Integer.class);
        Integer runningId = jdbc.queryForObject("""
            INSERT INTO agent_sessions (
                workspace_id, task, status, created_by, open_pull_request, deploy_to_dev,
                screenshot_paths, no_push, team_repository_id, trigger_kind,
                repo_url, repo_slug, container_id
            ) VALUES (?, 'analyze', 'running', 'test', FALSE, FALSE, '[]'::jsonb, TRUE, ?, 'analysis',
                      'https://github.com/acme/unlink-active.git', 'acme/unlink-active', 'ctr-run')
            RETURNING id
            """, Integer.class, wsRun, linkId);
        Integer pausedId = jdbc.queryForObject("""
            INSERT INTO agent_sessions (
                workspace_id, task, status, created_by, open_pull_request, deploy_to_dev,
                screenshot_paths, no_push, team_repository_id, trigger_kind,
                repo_url, repo_slug, container_id
            ) VALUES (?, 'analyze', 'paused', 'test', FALSE, FALSE, '[]'::jsonb, TRUE, ?, 'analysis',
                      'https://github.com/acme/unlink-active.git', 'acme/unlink-active', 'ctr-paused')
            RETURNING id
            """, Integer.class, wsPaused, linkId);

        mvc.perform(delete("/admin/teams/2001/repositories/" + linkId)
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isOk());

        for (Integer sessionId : java.util.List.of(runningId, pausedId)) {
            java.util.Map<String, Object> row = jdbc.queryForMap(
                "SELECT status, error, team_repository_id FROM agent_sessions WHERE id = ?", sessionId);
            // Still occupying until the agent runner honors cancel_requested.
            org.assertj.core.api.Assertions.assertThat(row.get("status"))
                .isIn("running", "paused");
            org.assertj.core.api.Assertions.assertThat(row.get("team_repository_id")).isNull();
            org.assertj.core.api.Assertions.assertThat((String) row.get("error"))
                .startsWith("cancel_requested:");
        }
    }

    @Test
    void delete_missingLinkReturns404() throws Exception {
        mvc.perform(delete("/admin/teams/2001/repositories/99999")
                .with(TestJwt.logosAdmin()))
           .andExpect(status().isNotFound());
    }
}
