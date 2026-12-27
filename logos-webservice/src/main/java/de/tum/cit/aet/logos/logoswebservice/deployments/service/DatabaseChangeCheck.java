package de.tum.cit.aet.logos.logoswebservice.deployments.service;

import java.io.ByteArrayInputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.UncheckedIOException;
import java.nio.charset.StandardCharsets;
import java.util.LinkedHashSet;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.ConcurrentHashMap;

import javax.xml.XMLConstants;
import javax.xml.parsers.DocumentBuilderFactory;
import javax.xml.parsers.ParserConfigurationException;

import org.springframework.core.io.ClassPathResource;
import org.springframework.stereotype.Component;
import org.w3c.dom.Element;
import org.w3c.dom.NodeList;
import org.xml.sax.SAXException;

/**
 * Whether a build knows every database change of the version that runs now. The webservice applies the changes of its
 * changelog when it starts, and nothing takes them back, so a build that lacks one of them may not start, or may not
 * work with the database. A build that has all of them is safe from this side: it only adds changes.
 *
 * <p>The check compares the changelog files that the master changelog of each version includes. A change set that a
 * newer version adds to a file that an older one already has is not seen: new database changes come in new files.
 */
@Component
public class DatabaseChangeCheck {

    /** The master changelog in the repository, as GitHub serves it for a commit. */
    static final String CHANGELOG_IN_REPOSITORY =
        "logos-webservice/src/main/resources/liquibase/changelog/master.xml";
    private static final String CHANGELOG_ON_CLASSPATH = "liquibase/changelog/master.xml";

    private final GitHubBuildSource source;
    /** The changelog files of the version that runs, in the order of the master changelog. */
    private final Set<String> running;
    /** The changelog files of other builds. A commit never changes, and a release tag is not moved. */
    private final Map<String, Set<String>> byRef = new ConcurrentHashMap<>();

    public DatabaseChangeCheck(GitHubBuildSource source) {
        this.source = source;
        try (InputStream changelog = new ClassPathResource(CHANGELOG_ON_CLASSPATH).getInputStream()) {
            this.running = includedFiles(changelog);
        } catch (IOException e) {
            throw new UncheckedIOException("The changelog of this version cannot be read", e);
        }
    }

    /**
     * The changelog files of the running version that the build of {@code ref} lacks, in their order. Throws
     * {@link BuildSourceException} if GitHub cannot tell.
     */
    public List<String> missingIn(String ref) {
        Set<String> theirs = byRef.get(ref);
        if (theirs == null) {
            String changelog = source.file(ref, CHANGELOG_IN_REPOSITORY)
                .orElseThrow(() -> new BuildSourceException("GitHub has no list of database changes for this tag."));
            theirs = includedFiles(new ByteArrayInputStream(changelog.getBytes(StandardCharsets.UTF_8)));
            if (byRef.size() > 500) {
                byRef.clear();
            }
            byRef.put(ref, theirs);
        }
        Set<String> found = theirs;
        return running.stream().filter(file -> !found.contains(file)).toList();
    }

    /** The names of the files that a master changelog includes. */
    private static Set<String> includedFiles(InputStream changelog) {
        try {
            DocumentBuilderFactory factory = DocumentBuilderFactory.newInstance();
            factory.setNamespaceAware(true);
            factory.setFeature("http://apache.org/xml/features/disallow-doctype-decl", true);
            factory.setFeature(XMLConstants.FEATURE_SECURE_PROCESSING, true);
            Element root = factory.newDocumentBuilder().parse(changelog).getDocumentElement();
            NodeList includes = root.getElementsByTagNameNS("*", "include");
            Set<String> files = new LinkedHashSet<>();
            for (int i = 0; i < includes.getLength(); i++) {
                String file = ((Element) includes.item(i)).getAttribute("file");
                if (!file.isBlank()) {
                    files.add(file.substring(file.lastIndexOf('/') + 1));
                }
            }
            // A changelog that lists its files in another way cannot be compared.
            if (files.isEmpty() || root.getElementsByTagNameNS("*", "includeAll").getLength() > 0) {
                throw new BuildSourceException("The list of database changes of this tag cannot be read.");
            }
            return files;
        } catch (ParserConfigurationException | SAXException | IOException e) {
            throw new BuildSourceException("The list of database changes of this tag cannot be read.", e);
        }
    }
}
