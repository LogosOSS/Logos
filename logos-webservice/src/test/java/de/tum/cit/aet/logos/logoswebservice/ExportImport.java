package de.tum.cit.aet.logos.logoswebservice;

import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

import java.util.Map;

import jakarta.servlet.ServletException;

import org.springframework.test.web.servlet.MockMvc;

import com.fasterxml.jackson.databind.ObjectMapper;

/** The configuration export and import of a Logos admin, through the API. */
public final class ExportImport {

    private ExportImport() {
    }

    /** The data of an export: the rows of each table, by table name. A test can change them before the import. */
    @SuppressWarnings("unchecked")
    public static Map<String, Object> export(MockMvc mvc, ObjectMapper json) throws Exception {
        String body = mvc.perform(post("/logosdb/export").with(TestJwt.logosAdmin())
                .contentType("application/json").content("{}"))
            .andExpect(status().isOk()).andReturn().getResponse().getContentAsString();
        return (Map<String, Object>) json.readValue(body, Map.class).get("result");
    }

    /**
     * Imports the data of an export. The import is one transaction that empties whole tables. A job that starts
     * together with the context (the refresh of prices and capabilities) can hold a lock on one of them, and PostgreSQL
     * then ends one of the two transactions with a deadlock. Nothing of the import is kept in that case, so it starts
     * again.
     */
    public static void importData(MockMvc mvc, ObjectMapper json, Map<String, Object> data) throws Exception {
        String body = json.writeValueAsString(Map.of("json_data", data));
        for (int attempt = 1; ; attempt++) {
            try {
                mvc.perform(post("/logosdb/import").with(TestJwt.logosAdmin())
                        .contentType("application/json").content(body))
                    .andExpect(status().isOk());
                return;
            } catch (ServletException e) {
                if (attempt == 3) {
                    throw e;
                }
            }
        }
    }
}
