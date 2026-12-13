package de.tum.cit.aet.logos.logoswebservice.identity.service;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;

import java.nio.file.Files;
import java.nio.file.Path;
import java.nio.file.attribute.PosixFilePermissions;
import java.util.Base64;

import javax.crypto.SecretKey;
import javax.crypto.spec.SecretKeySpec;

import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.io.TempDir;

class RepoCredentialCryptoTest {

    @Test
    void encryptDecrypt_roundTrips() {
        byte[] keyBytes = new byte[32];
        for (int i = 0; i < keyBytes.length; i++) {
            keyBytes[i] = (byte) i;
        }
        SecretKey key = new SecretKeySpec(keyBytes, "AES");
        RepoCredentialCrypto crypto = new RepoCredentialCrypto(key);

        String pem = "-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n-----END OPENSSH PRIVATE KEY-----\n";
        String encrypted = crypto.encrypt(pem);
        assertThat(encrypted).isNotEqualTo(pem);
        assertThat(Base64.getDecoder().decode(encrypted).length).isGreaterThan(12);
        assertThat(crypto.decrypt(encrypted)).isEqualTo(pem);
        assertThat(RepoCredentialCrypto.fingerprint(pem)).hasSize(64);
    }

    @Test
    void withoutKey_reportsUnconfiguredAndRefusesCrypto() {
        RepoCredentialCrypto crypto = new RepoCredentialCrypto(null);

        assertThat(crypto.isConfigured()).isFalse();
        assertThatThrownBy(() -> crypto.encrypt("pem"))
            .isInstanceOf(IllegalStateException.class)
            .hasMessageContaining("No repository credential key");
        assertThatThrownBy(() -> crypto.decrypt("Y2lwaGVydGV4dC1wbGFjZWhvbGRlcg=="))
            .isInstanceOf(IllegalStateException.class);
    }

    @Test
    void keyFile_isGeneratedOnceAndReused(@TempDir Path dir) throws Exception {
        Path keyFile = dir.resolve("repo-credentials/aes.key");

        byte[] first = RepoCredentialCrypto.loadOrCreateKeyFile(keyFile);
        byte[] second = RepoCredentialCrypto.loadOrCreateKeyFile(keyFile);

        assertThat(first).hasSize(32).isEqualTo(second);
        assertThat(Base64.getDecoder().decode(Files.readString(keyFile).trim())).isEqualTo(first);
        assertThat(PosixFilePermissions.toString(Files.getPosixFilePermissions(keyFile))).isEqualTo("rw-------");
        try (var files = Files.list(keyFile.getParent())) {
            assertThat(files).containsExactly(keyFile);
        }

        RepoCredentialCrypto writer = new RepoCredentialCrypto(new SecretKeySpec(first, "AES"));
        RepoCredentialCrypto reader = new RepoCredentialCrypto(new SecretKeySpec(second, "AES"));
        assertThat(reader.decrypt(writer.encrypt("pem"))).isEqualTo("pem");
    }

    @Test
    void keyFile_rejectsMalformedContent(@TempDir Path dir) throws Exception {
        Path keyFile = dir.resolve("aes.key");
        Files.writeString(keyFile, Base64.getEncoder().encodeToString(new byte[16]));

        assertThatThrownBy(() -> RepoCredentialCrypto.loadOrCreateKeyFile(keyFile))
            .isInstanceOf(IllegalStateException.class);
    }

    @Test
    void keyFromFile_returnsNullWhenTheFileCannotBeCreated(@TempDir Path dir) throws Exception {
        Path blocker = Files.writeString(dir.resolve("not-a-directory"), "x");

        assertThat(RepoCredentialCrypto.keyFromFile(blocker.resolve("aes.key"))).isNull();
        assertThat(RepoCredentialCrypto.keyFromFile(dir.resolve("aes.key"))).isNotNull();
    }

    @Test
    void keyFile_existingKeyIsReadWithoutWritingToItsDirectory(@TempDir Path dir) throws Exception {
        Path keyDir = Files.createDirectory(dir.resolve("repo-credentials"));
        Path keyFile = keyDir.resolve("aes.key");
        byte[] stored = RepoCredentialCrypto.loadOrCreateKeyFile(keyFile);
        Files.setPosixFilePermissions(keyDir, PosixFilePermissions.fromString("r-x------"));
        try {
            assertThat(RepoCredentialCrypto.loadOrCreateKeyFile(keyFile)).isEqualTo(stored);
        }
        finally {
            Files.setPosixFilePermissions(keyDir, PosixFilePermissions.fromString("rwx------"));
        }
    }

    @Test
    void createKeyFileIfAbsent_keepsAKeyCreatedConcurrently(@TempDir Path dir) throws Exception {
        Path keyFile = dir.resolve("aes.key");
        byte[] first = RepoCredentialCrypto.loadOrCreateKeyFile(keyFile);

        RepoCredentialCrypto.createKeyFileIfAbsent(keyFile);

        assertThat(RepoCredentialCrypto.loadOrCreateKeyFile(keyFile)).isEqualTo(first);
        try (var files = Files.list(dir)) {
            assertThat(files).containsExactly(keyFile);
        }
    }
}
