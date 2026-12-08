package de.tum.cit.aet.logos.logoswebservice.identity.service;

import java.nio.ByteBuffer;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.FileAlreadyExistsException;
import java.nio.file.NoSuchFileException;
import java.nio.file.Files;
import java.nio.file.Path;
import java.nio.file.attribute.PosixFilePermissions;
import java.security.MessageDigest;
import java.security.SecureRandom;
import java.util.Arrays;
import java.util.Base64;
import java.util.concurrent.atomic.AtomicBoolean;

import javax.crypto.Cipher;
import javax.crypto.SecretKey;
import javax.crypto.spec.GCMParameterSpec;
import javax.crypto.spec.SecretKeySpec;

import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.stereotype.Component;

/**
 * AES-GCM helpers for deploy-key PEMs stored in {@code team_repository_credentials}.
 *
 * <p>Key material is resolved in this order:
 * <ol>
 *   <li>{@code LOGOS_REPO_CREDENTIALS_KEY} (URL-safe or standard Base64 of exactly 32 bytes),
 *       an optional override;</li>
 *   <li>the documented development key, only with {@code LOGOS_REPO_CREDENTIALS_DEV_FALLBACK=true};</li>
 *   <li>the key file {@link #DEFAULT_KEY_FILE}, generated randomly on first use. It lives on a
 *       volume outside the database, so a database dump alone does not reveal stored deploy
 *       keys, and logos-agent reads the same file to decrypt them for checkouts.</li>
 * </ol>
 *
 * <p>When no key can be resolved (the key file cannot be read or created), the bean still
 * starts so linking public repositories keeps working; only {@link #encrypt} and
 * {@link #decrypt} fail.
 */
@Component
public class RepoCredentialCrypto {

    private static final Logger log = LoggerFactory.getLogger(RepoCredentialCrypto.class);

    /** Documented development fallback — only with DEV_FALLBACK=true. */
    static final String DEV_DEFAULT_PASSPHRASE = // NOSONAR public development fallback shared with logos-agent, used only with DEV_FALLBACK=true
        "logos-dev-repo-credentials-key-do-not-use-in-prod";

    private static final String ENV_KEY = "LOGOS_REPO_CREDENTIALS_KEY";
    private static final String ENV_DEV_FALLBACK = "LOGOS_REPO_CREDENTIALS_DEV_FALLBACK";
    /** Generated key, shared with logos-agent through a volume. */
    static final Path DEFAULT_KEY_FILE = Path.of("/var/lib/logos/repo-credentials/aes.key");
    private static final int KEY_BYTES = 32;
    private static final int IV_BYTES = 12;
    private static final int TAG_BITS = 128;

    private static final SecureRandom RANDOM = new SecureRandom();

    private final SecretKey secretKey;
    private static final AtomicBoolean DEV_WARNED = new AtomicBoolean(false);

    @Autowired
    public RepoCredentialCrypto() {
        this(resolveKey(DEFAULT_KEY_FILE));
        if (secretKey == null) {
            log.warn("No repository credential key is available; storing private repository deploy keys is disabled.");
        }
    }

    RepoCredentialCrypto(SecretKey secretKey) {
        this.secretKey = secretKey;
    }

    /** Whether a key is available, i.e. deploy keys can be stored and read. */
    public boolean isConfigured() {
        return secretKey != null;
    }

    public String encrypt(String plaintext) {
        if (plaintext == null) {
            throw new IllegalArgumentException("plaintext must not be null");
        }
        requireKey();
        try {
            byte[] iv = new byte[IV_BYTES];
            RANDOM.nextBytes(iv);
            Cipher cipher = Cipher.getInstance("AES/GCM/NoPadding");
            cipher.init(Cipher.ENCRYPT_MODE, secretKey, new GCMParameterSpec(TAG_BITS, iv));
            byte[] ciphertext = cipher.doFinal(plaintext.getBytes(StandardCharsets.UTF_8));
            ByteBuffer buf = ByteBuffer.allocate(iv.length + ciphertext.length);
            buf.put(iv);
            buf.put(ciphertext);
            return Base64.getEncoder().encodeToString(buf.array());
        }
        catch (Exception e) {
            throw new IllegalStateException("Failed to encrypt repository credential", e);
        }
    }

    public String decrypt(String encoded) {
        if (encoded == null || encoded.isBlank()) {
            throw new IllegalArgumentException("ciphertext must not be blank");
        }
        requireKey();
        try {
            byte[] all = Base64.getDecoder().decode(encoded);
            if (all.length <= IV_BYTES) {
                throw new IllegalArgumentException("ciphertext too short");
            }
            byte[] iv = Arrays.copyOfRange(all, 0, IV_BYTES);
            byte[] ciphertext = Arrays.copyOfRange(all, IV_BYTES, all.length);
            Cipher cipher = Cipher.getInstance("AES/GCM/NoPadding");
            cipher.init(Cipher.DECRYPT_MODE, secretKey, new GCMParameterSpec(TAG_BITS, iv));
            return new String(cipher.doFinal(ciphertext), StandardCharsets.UTF_8);
        }
        catch (IllegalArgumentException e) {
            throw e;
        }
        catch (Exception e) {
            throw new IllegalStateException("Failed to decrypt repository credential", e);
        }
    }

    private void requireKey() {
        if (secretKey == null) {
            throw new IllegalStateException(
                "No repository credential key is available: " + DEFAULT_KEY_FILE
                    + " could not be read or created and " + ENV_KEY + " is unset.");
        }
    }

    /** SHA-256 hex fingerprint of the stored PEM (or any string payload). */
    public static String fingerprint(String pem) {
        try {
            MessageDigest digest = MessageDigest.getInstance("SHA-256");
            byte[] hash = digest.digest(pem.getBytes(StandardCharsets.UTF_8));
            StringBuilder sb = new StringBuilder(hash.length * 2);
            for (byte b : hash) {
                sb.append(String.format("%02x", b));
            }
            return sb.toString();
        }
        catch (Exception e) {
            throw new IllegalStateException("Failed to fingerprint credential", e);
        }
    }

    /** Returns {@code null} only when no override is set and the key file is unusable. */
    static SecretKey resolveKey(Path keyFile) {
        String env = System.getenv(ENV_KEY);
        if (env != null && !env.isBlank()) {
            byte[] raw;
            try {
                raw = Base64.getDecoder().decode(env.trim());
            }
            catch (IllegalArgumentException e) {
                raw = Base64.getUrlDecoder().decode(env.trim());
            }
            if (raw.length != KEY_BYTES) {
                throw new IllegalStateException(
                    ENV_KEY + " must decode to exactly " + KEY_BYTES + " bytes, got " + raw.length);
            }
            return new SecretKeySpec(raw, "AES");
        }
        String allowDev = System.getenv(ENV_DEV_FALLBACK);
        if (allowDev == null || !allowDev.equalsIgnoreCase("true")) {
            return keyFromFile(keyFile);
        }
        if (DEV_WARNED.compareAndSet(false, true)) {
            log.warn(
                "{} is unset and {}=true; deriving AES key from the documented development "
                    + "default. Do not use this for real deploy keys.",
                ENV_KEY, ENV_DEV_FALLBACK);
        }
        try {
            byte[] raw = MessageDigest.getInstance("SHA-256")
                .digest(DEV_DEFAULT_PASSPHRASE.getBytes(StandardCharsets.UTF_8));
            return new SecretKeySpec(raw, "AES");
        }
        catch (Exception e) {
            throw new IllegalStateException("Failed to derive development credential key", e);
        }
    }

    /** The generated key file's key, or {@code null} when it can neither be read nor created. */
    static SecretKey keyFromFile(Path keyFile) {
        try {
            return new SecretKeySpec(loadOrCreateKeyFile(keyFile), "AES");
        }
        catch (IOException | RuntimeException e) {
            log.warn("Cannot read or create repository credential key file {}: {}", keyFile, e.toString());
            return null;
        }
    }

    /**
     * Reads the Base64 key from {@code keyFile}, generating it first only if the file is missing,
     * so an existing key stays readable even when its directory does not accept writes.
     */
    static byte[] loadOrCreateKeyFile(Path keyFile) throws IOException {
        String encoded;
        try {
            encoded = Files.readString(keyFile, StandardCharsets.US_ASCII);
        }
        catch (NoSuchFileException e) {
            createKeyFileIfAbsent(keyFile);
            encoded = Files.readString(keyFile, StandardCharsets.US_ASCII);
        }
        byte[] raw = Base64.getDecoder().decode(encoded.trim());
        if (raw.length != KEY_BYTES) {
            throw new IllegalStateException(keyFile + " must hold Base64 of exactly " + KEY_BYTES + " bytes");
        }
        return raw;
    }

    /**
     * Writes a random key to a temporary file and hard-links it into place. The link fails when
     * {@code keyFile} exists, so concurrent replicas settle on the first key written.
     */
    static void createKeyFileIfAbsent(Path keyFile) throws IOException {
        Files.createDirectories(keyFile.getParent());
        byte[] fresh = new byte[KEY_BYTES];
        RANDOM.nextBytes(fresh);
        Path tmp = Files.createTempFile(keyFile.getParent(), ".aes.key", ".tmp",
            PosixFilePermissions.asFileAttribute(PosixFilePermissions.fromString("rw-------")));
        try {
            Files.writeString(tmp, Base64.getEncoder().encodeToString(fresh) + "\n", StandardCharsets.US_ASCII);
            Files.createLink(keyFile, tmp);
            log.info("Generated repository credential key {}", keyFile);
        }
        catch (FileAlreadyExistsException e) {
            log.debug("Repository credential key {} was created concurrently; keeping it", keyFile);
        }
        finally {
            Files.deleteIfExists(tmp);
        }
    }
}
