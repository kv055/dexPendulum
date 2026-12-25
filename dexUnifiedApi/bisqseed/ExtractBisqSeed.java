import org.bitcoinj.crypto.KeyCrypterException;
import org.bitcoinj.wallet.DeterministicSeed;
import org.bitcoinj.wallet.UnreadableWalletException;
import org.bitcoinj.wallet.Wallet;

import javax.crypto.Cipher;
import javax.crypto.spec.GCMParameterSpec;
import javax.crypto.spec.SecretKeySpec;
import java.io.File;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.security.SecureRandom;
import java.util.Base64;
import java.util.List;

public final class ExtractBisqSeed {
    public static void main(String[] args) throws Exception {
        if (args.length < 1 || args.length > 2) {
            System.err.println("usage: ExtractBisqSeed <wallet-file> [wallet-password]");
            System.exit(2);
        }

        File walletFile = new File(args[0]);
        if (!walletFile.isFile()) {
            System.err.println("wallet file not found: " + walletFile);
            System.exit(2);
        }

        String walletPassword = args.length == 2 ? args[1] : "";
        Wallet wallet = loadWallet(walletFile);
        DeterministicSeed seed = wallet.getKeyChainSeed();
        if (seed == null) {
            throw new IllegalStateException("wallet has no deterministic seed");
        }

        if (seed.isEncrypted()) {
            if (walletPassword == null || walletPassword.isEmpty()) {
                throw new IllegalStateException("wallet seed is encrypted but no wallet password was provided");
            }
            if (wallet.getKeyCrypter() == null) {
                throw new IllegalStateException("wallet seed is encrypted but no key crypter is available");
            }
            var aesKey = wallet.getKeyCrypter().deriveKey(walletPassword);
            try {
                seed = seed.decrypt(wallet.getKeyCrypter(), walletPassword, aesKey);
            } catch (KeyCrypterException e) {
                throw new IllegalStateException("failed to decrypt wallet seed", e);
            }
        }

        List<String> mnemonicWords = seed.getMnemonicCode();
        if (mnemonicWords == null || mnemonicWords.isEmpty()) {
            throw new IllegalStateException("wallet mnemonic is empty");
        }
        String mnemonic = String.join(" ", mnemonicWords).trim();
        String outputMnemonic = encryptCredentialValue(mnemonic);

        long creationTimeSeconds = seed.getCreationTimeSeconds();
        System.out.println("BISQ_SEED_MNEMONIC=" + outputMnemonic);
        if (creationTimeSeconds > 0) {
            System.out.println("BISQ_SEED_CREATED_AT=" + java.time.Instant.ofEpochSecond(creationTimeSeconds));
        } else {
            System.out.println("BISQ_SEED_CREATED_AT=");
        }
    }

    // Matches commons/credentialcrypto enc:v1:<keyID>:<rawBase64(nonce||gcmSealed)>
    // with AAD = "enc:v1:<keyID>". Fails closed when APP_ENCRYPTION_KEY is unset
    // unless ALLOW_PLAINTEXT_SEED_BACKUP=true is explicitly set for local dev.
    private static String encryptCredentialValue(String plaintext) throws Exception {
        String rawKey = System.getenv("APP_ENCRYPTION_KEY");
        if (rawKey == null || rawKey.trim().isEmpty()) {
            if ("true".equalsIgnoreCase(System.getenv("ALLOW_PLAINTEXT_SEED_BACKUP"))) {
                return plaintext;
            }
            throw new IllegalStateException("APP_ENCRYPTION_KEY is required to encrypt Bisq seed backup");
        }
        byte[] key = Base64.getDecoder().decode(rawKey.trim());
        if (key.length != 32) {
            throw new IllegalStateException("APP_ENCRYPTION_KEY must decode to exactly 32 bytes");
        }
        byte[] hash = MessageDigest.getInstance("SHA-256").digest(key);
        String keyId = String.format("%02x%02x%02x%02x", hash[0], hash[1], hash[2], hash[3]);
        String header = "enc:v1:" + keyId;

        byte[] nonce = new byte[12];
        new SecureRandom().nextBytes(nonce);

        Cipher cipher = Cipher.getInstance("AES/GCM/NoPadding");
        cipher.init(Cipher.ENCRYPT_MODE, new SecretKeySpec(key, "AES"), new GCMParameterSpec(128, nonce));
        cipher.updateAAD(header.getBytes(StandardCharsets.UTF_8));
        byte[] sealed = cipher.doFinal(plaintext.getBytes(StandardCharsets.UTF_8));

        byte[] combined = new byte[nonce.length + sealed.length];
        System.arraycopy(nonce, 0, combined, 0, nonce.length);
        System.arraycopy(sealed, 0, combined, nonce.length, sealed.length);
        return header + ":" + Base64.getEncoder().withoutPadding().encodeToString(combined);
    }

    private static Wallet loadWallet(File walletFile) throws UnreadableWalletException {
        try {
            return Wallet.loadFromFile(walletFile);
        } catch (UnreadableWalletException e) {
            throw e;
        } catch (RuntimeException e) {
            throw e;
        }
    }
}
