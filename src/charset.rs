//! Text character-encoding detection matching `saintfish/chardet` with a
//! UTF-8 fast path.

use crate::charset_tables::{
    CENTRAL_TRIGRAMS, LATIN_TRIGRAMS, MAP_8859_1, MAP_8859_2, MAP_8859_5, MAP_8859_6, MAP_8859_7,
    MAP_8859_8, MAP_8859_9, MAP_IBM420_AR, MAP_IBM424_HE, MAP_KOI8_R, MAP_WINDOWS_1251,
    MAP_WINDOWS_1256, PAIRS_BIG5, PAIRS_EUC_JP, PAIRS_EUC_KR, PAIRS_GB_18030, PAIRS_SJIS,
    TRIGRAMS_8859_5_RU, TRIGRAMS_8859_6_AR, TRIGRAMS_8859_7_EL, TRIGRAMS_8859_8_HE,
    TRIGRAMS_8859_8_I_HE, TRIGRAMS_8859_9_TR, TRIGRAMS_IBM420_AR_LTR, TRIGRAMS_IBM420_AR_RTL,
    TRIGRAMS_IBM424_HE_LTR, TRIGRAMS_IBM424_HE_RTL, TRIGRAMS_KOI8_R, TRIGRAMS_WINDOWS_1251,
    TRIGRAMS_WINDOWS_1256,
};

/// Maximum number of leading bytes inspected for content and charset sniffing.
pub const SNIFF_LEN: usize = 512;

// Exclusive minimum confidence score.
const MIN_CONFIDENCE: u64 = 50;

const ISO_2022_JP_ESCAPES: &[&[u8]] = &[
    b"$(C", b"$(D", b"$@", b"$A", b"$B", b"&@", b"(B", b"(H", b"(I", b"(J", b".A", b".F",
];

const ISO_2022_KR_ESCAPES: &[&[u8]] = &[b"$)C"];

const ISO_2022_CN_ESCAPES: &[&[u8]] = &[
    b"$)A", b"$)G", b"$*H", b"$)E", b"$+I", b"$+J", b"$+K", b"$+L", b"$+M", b"N", b"O",
];

#[derive(Clone, Copy)]
enum Endian {
    Big,
    Little,
}

#[derive(Clone, Copy)]
enum MultibyteFamily {
    ShiftJis,
    Gb18030,
    EucJp,
    EucKr,
    Big5,
}

struct CharsetMatch {
    name: Option<&'static str>,
    confidence: u64,
}

impl CharsetMatch {
    fn new() -> Self {
        Self {
            name: None,
            confidence: MIN_CONFIDENCE,
        }
    }

    fn consider(&mut self, name: &'static str, score: u64) {
        if score > self.confidence {
            self.name = Some(name);
            self.confidence = score;
        }
    }
}

fn is_valid_utf8_sample(data: &[u8]) -> bool {
    match std::str::from_utf8(data) {
        Ok(_) => true,
        // A 512-byte read can split a multi-byte UTF-8 sequence at the boundary.
        Err(err) => err.error_len().is_none() && data.len() == SNIFF_LEN && err.valid_up_to() > 0,
    }
}

/// Detects the character encoding of up to the first [`SNIFF_LEN`] bytes of
/// `data`, checking UTF-8 validity first and falling back to [`detect_chardet`].
#[must_use]
pub fn detect_charset(data: &[u8]) -> Option<&'static str> {
    let sample = &data[..data.len().min(SNIFF_LEN)];
    if sample.is_empty() {
        return None;
    }
    if is_valid_utf8_sample(sample) {
        return Some("utf-8");
    }
    detect_chardet(sample)
}

/// Runs the `saintfish/chardet` text detector over up to [`SNIFF_LEN`] bytes
/// of `data`, returning the highest-scoring charset with confidence above 50.
#[must_use]
pub fn detect_chardet(data: &[u8]) -> Option<&'static str> {
    // Scoring models adapted from https://github.com/saintfish/chardet/tree/5e3ef4b5456d.
    let sample = &data[..data.len().min(SNIFF_LEN)];
    if sample.is_empty() {
        return None;
    }

    if sample.starts_with(&[0xFE, 0xFF]) {
        return Some("UTF-16BE");
    }
    if sample.starts_with(&[0xFF, 0xFE]) && !sample.starts_with(&[0xFF, 0xFE, 0x00, 0x00]) {
        return Some("UTF-16LE");
    }

    let mut best = CharsetMatch::new();
    best.consider("UTF-8", utf8_score(sample));
    best.consider("UTF-32BE", utf32_score(sample, Endian::Big));
    best.consider("UTF-32LE", utf32_score(sample, Endian::Little));
    if best.confidence == 100 {
        return best.name;
    }

    match_multibyte(sample, &mut best);
    if best.confidence < 100 {
        match_single_byte(sample, &mut best);
    }
    best.name
}

fn unicode_score(has_bom: bool, valid: u64, invalid: u64) -> u64 {
    if invalid == 0 && (has_bom || valid > 3) {
        100
    } else if (invalid == 0 && valid > 0) || (has_bom && valid > invalid * 10) {
        80
    } else {
        0
    }
}

fn utf32_score(sample: &[u8], endian: Endian) -> u64 {
    let mut has_bom = false;
    let mut valid = 0_u64;
    let mut invalid = 0_u64;

    for (idx, &bytes) in sample.as_chunks::<4>().0.iter().enumerate() {
        let code = match endian {
            Endian::Big => u32::from_be_bytes(bytes),
            Endian::Little => u32::from_le_bytes(bytes),
        };
        if idx == 0 {
            has_bom = code == 0xFEFF;
        }
        if code > 0x10_FFFF || (0xD800..=0xDFFF).contains(&code) {
            invalid += 1;
        } else {
            valid += 1;
        }
    }

    unicode_score(has_bom, valid, invalid)
}

fn utf8_score(sample: &[u8]) -> u64 {
    let has_bom = sample.starts_with(&[0xEF, 0xBB, 0xBF]);
    let mut valid = 0_u64;
    let mut invalid = 0_u64;
    let mut rest = sample;

    while !rest.is_empty() {
        match std::str::from_utf8(rest) {
            Ok(s) => {
                valid += s.chars().filter(|c| c.len_utf8() > 1).count() as u64;
                break;
            }
            Err(err) => {
                if let Ok(s) = std::str::from_utf8(&rest[..err.valid_up_to()]) {
                    valid += s.chars().filter(|c| c.len_utf8() > 1).count() as u64;
                }
                match err.error_len() {
                    Some(bad_len) => {
                        if !has_bom {
                            return 0;
                        }
                        invalid += bad_len as u64;
                        rest = &rest[err.valid_up_to() + bad_len..];
                    }
                    // Trailing incomplete UTF-8 sequence at the sample boundary.
                    None => break,
                }
            }
        }
    }

    unicode_score(has_bom, valid, invalid)
}

fn match_multibyte(sample: &[u8], best: &mut CharsetMatch) {
    best.consider(
        "Shift_JIS",
        pair_score(sample, MultibyteFamily::ShiftJis, &PAIRS_SJIS),
    );
    best.consider(
        "GB18030",
        pair_score(sample, MultibyteFamily::Gb18030, &PAIRS_GB_18030),
    );
    best.consider(
        "EUC-JP",
        pair_score(sample, MultibyteFamily::EucJp, &PAIRS_EUC_JP),
    );
    best.consider(
        "EUC-KR",
        pair_score(sample, MultibyteFamily::EucKr, &PAIRS_EUC_KR),
    );
    best.consider(
        "Big5",
        pair_score(sample, MultibyteFamily::Big5, &PAIRS_BIG5),
    );
    if sample.contains(&0x1B) {
        match_escapes(sample, best);
    }
}

fn match_escapes(sample: &[u8], best: &mut CharsetMatch) {
    best.consider("ISO-2022-JP", escape_score(sample, ISO_2022_JP_ESCAPES));
    best.consider("ISO-2022-KR", escape_score(sample, ISO_2022_KR_ESCAPES));
    best.consider("ISO-2022-CN", escape_score(sample, ISO_2022_CN_ESCAPES));
}

fn escape_score(sample: &[u8], escapes: &[&[u8]]) -> u64 {
    let mut designated = false;
    let mut hits = 0_u64;
    let mut total = 0_u64;
    let mut shifts = 0_u64;

    for (i, &b) in sample.iter().enumerate() {
        if b == 0x0E || b == 0x0F {
            shifts += 1;
        }
        if b != 0x1B {
            continue;
        }
        total += 1;
        let tail = &sample[i + 1..];
        for &escape in escapes {
            if tail.starts_with(escape) {
                if escape != b"(B" && escape != b"N" && escape != b"O" {
                    designated = true;
                }
                hits += 1;
                break;
            }
        }
    }

    if !designated || 2 * hits <= total {
        return 0;
    }
    let score = 100 * (2 * hits - total) / total;
    let penalty = 10 * (5 - (hits + shifts).min(5));
    score.saturating_sub(penalty)
}

fn is_euc_byte(c: u8) -> bool {
    (0xA1..=0xFE).contains(&c)
}

fn pair_score(sample: &[u8], family: MultibyteFamily, frequent: &[u32]) -> u64 {
    let mut i = 0;
    let mut pairs = 0_u64;
    let mut common = 0_u64;

    while i < sample.len() {
        let first = sample[i];
        i += 1;
        if first <= 0x7F {
            continue;
        }
        if matches!(family, MultibyteFamily::ShiftJis) && (0xA1..=0xDF).contains(&first) {
            continue;
        }
        if matches!(family, MultibyteFamily::Gb18030) && first == 0x80 {
            continue;
        }

        let valid_lead = match family {
            MultibyteFamily::ShiftJis => {
                (0x81..=0x9F).contains(&first) || (0xE0..=0xFC).contains(&first)
            }
            MultibyteFamily::Big5 => (0xA1..=0xF9).contains(&first),
            MultibyteFamily::Gb18030 => (0x81..=0xFE).contains(&first),
            MultibyteFamily::EucJp => first == 0x8E || first == 0x8F || is_euc_byte(first),
            MultibyteFamily::EucKr => is_euc_byte(first),
        };
        if !valid_lead {
            return 0;
        }

        let Some(&second) = sample.get(i) else {
            break;
        };
        i += 1;
        let mut width = 2_u8;
        let trail = second >= 0x40 && second != 0x7F;

        match family {
            MultibyteFamily::ShiftJis => {
                if !trail || second > 0xFC {
                    return 0;
                }
            }
            MultibyteFamily::Big5 => {
                if !trail || (second > 0x7E && !is_euc_byte(second)) {
                    return 0;
                }
            }
            MultibyteFamily::Gb18030 => {
                if second.is_ascii_digit() {
                    width = 4;
                    let Some(&third) = sample.get(i) else {
                        break;
                    };
                    i += 1;
                    if !(0x81..=0xFE).contains(&third) {
                        return 0;
                    }
                    let Some(&fourth) = sample.get(i) else {
                        break;
                    };
                    i += 1;
                    if !fourth.is_ascii_digit() {
                        return 0;
                    }
                } else if !trail || second > 0xFE {
                    return 0;
                }
            }
            MultibyteFamily::EucJp => {
                if first == 0x8E {
                    if !(0xA1..=0xDF).contains(&second) {
                        return 0;
                    }
                } else if first == 0x8F {
                    width = 3;
                    if !is_euc_byte(second) {
                        return 0;
                    }
                    let Some(&third) = sample.get(i) else {
                        break;
                    };
                    i += 1;
                    if !is_euc_byte(third) {
                        return 0;
                    }
                } else if !is_euc_byte(second) {
                    return 0;
                }
            }
            MultibyteFamily::EucKr => {
                if !is_euc_byte(second) {
                    return 0;
                }
            }
        }

        pairs += 1;
        let code = (u32::from(first) << 8) | u32::from(second);
        if width == 2 && frequent.binary_search(&code).is_ok() {
            common += 1;
        }
    }

    if pairs <= 10 {
        return 0;
    }
    let scale = 90.0 / (pairs as f64 / 4.0).ln();
    let score = ((common + 1) as f64).ln() * scale + 10.0;
    (score as u64).min(100)
}

fn trigram_score(sample: &[u8], mapping: &[u8; 256], trigrams: &[u32], space_char: u8) -> u64 {
    let mut key = 0_u32;
    let mut count = 0_u64;
    let mut hits = 0_u64;

    for i in 0..=sample.len() {
        let c = if i == sample.len() {
            space_char
        } else {
            mapping[usize::from(sample[i])]
        };
        if c == 0 || (c == space_char && (key & 0xFF) == u32::from(space_char)) {
            continue;
        }
        key = ((key & 0xFFFF) << 8) | u32::from(c);
        count += 1;
        if trigrams.binary_search(&key).is_ok() {
            hits += 1;
        }
    }

    if count == 0 {
        return 0;
    }
    let rate = hits as f64 / count as f64;
    if rate > 0.33 {
        98
    } else {
        (rate * 300.0) as u64
    }
}

fn match_single_byte(sample: &[u8], best: &mut CharsetMatch) {
    let has_c1 = sample.iter().any(|&b| (0x80..=0x9F).contains(&b));
    let latin = if has_c1 { "windows-1252" } else { "ISO-8859-1" };
    let central = if has_c1 { "windows-1250" } else { "ISO-8859-2" };

    for &table in LATIN_TRIGRAMS {
        best.consider(latin, trigram_score(sample, &MAP_8859_1, table, 0x20));
    }
    for &table in CENTRAL_TRIGRAMS {
        best.consider(central, trigram_score(sample, &MAP_8859_2, table, 0x20));
    }
    best.consider(
        "ISO-8859-5",
        trigram_score(sample, &MAP_8859_5, &TRIGRAMS_8859_5_RU, 0x20),
    );
    best.consider(
        "ISO-8859-6",
        trigram_score(sample, &MAP_8859_6, &TRIGRAMS_8859_6_AR, 0x20),
    );
    best.consider(
        if has_c1 { "windows-1253" } else { "ISO-8859-7" },
        trigram_score(sample, &MAP_8859_7, &TRIGRAMS_8859_7_EL, 0x20),
    );
    best.consider(
        if has_c1 {
            "windows-1255"
        } else {
            "ISO-8859-8-I"
        },
        trigram_score(sample, &MAP_8859_8, &TRIGRAMS_8859_8_I_HE, 0x20),
    );
    best.consider(
        if has_c1 { "windows-1255" } else { "ISO-8859-8" },
        trigram_score(sample, &MAP_8859_8, &TRIGRAMS_8859_8_HE, 0x20),
    );
    best.consider(
        if has_c1 { "windows-1254" } else { "ISO-8859-9" },
        trigram_score(sample, &MAP_8859_9, &TRIGRAMS_8859_9_TR, 0x20),
    );
    best.consider(
        "windows-1256",
        trigram_score(sample, &MAP_WINDOWS_1256, &TRIGRAMS_WINDOWS_1256, 0x20),
    );
    best.consider(
        "windows-1251",
        trigram_score(sample, &MAP_WINDOWS_1251, &TRIGRAMS_WINDOWS_1251, 0x20),
    );
    best.consider(
        "KOI8-R",
        trigram_score(sample, &MAP_KOI8_R, &TRIGRAMS_KOI8_R, 0x20),
    );
    best.consider(
        "IBM424_rtl",
        trigram_score(sample, &MAP_IBM424_HE, &TRIGRAMS_IBM424_HE_RTL, 0x40),
    );
    best.consider(
        "IBM424_ltr",
        trigram_score(sample, &MAP_IBM424_HE, &TRIGRAMS_IBM424_HE_LTR, 0x40),
    );
    best.consider(
        "IBM420_rtl",
        trigram_score(sample, &MAP_IBM420_AR, &TRIGRAMS_IBM420_AR_RTL, 0x40),
    );
    best.consider(
        "IBM420_ltr",
        trigram_score(sample, &MAP_IBM420_AR, &TRIGRAMS_IBM420_AR_LTR, 0x40),
    );
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn all_lookup_tables_are_strictly_sorted_for_binary_search() {
        let mut tables: Vec<(&str, &[u32])> = vec![
            ("TRIGRAMS_8859_5_RU", &TRIGRAMS_8859_5_RU),
            ("TRIGRAMS_8859_6_AR", &TRIGRAMS_8859_6_AR),
            ("TRIGRAMS_8859_7_EL", &TRIGRAMS_8859_7_EL),
            ("TRIGRAMS_8859_8_I_HE", &TRIGRAMS_8859_8_I_HE),
            ("TRIGRAMS_8859_8_HE", &TRIGRAMS_8859_8_HE),
            ("TRIGRAMS_8859_9_TR", &TRIGRAMS_8859_9_TR),
            ("TRIGRAMS_WINDOWS_1256", &TRIGRAMS_WINDOWS_1256),
            ("TRIGRAMS_WINDOWS_1251", &TRIGRAMS_WINDOWS_1251),
            ("TRIGRAMS_KOI8_R", &TRIGRAMS_KOI8_R),
            ("TRIGRAMS_IBM424_HE_RTL", &TRIGRAMS_IBM424_HE_RTL),
            ("TRIGRAMS_IBM424_HE_LTR", &TRIGRAMS_IBM424_HE_LTR),
            ("TRIGRAMS_IBM420_AR_RTL", &TRIGRAMS_IBM420_AR_RTL),
            ("TRIGRAMS_IBM420_AR_LTR", &TRIGRAMS_IBM420_AR_LTR),
            ("PAIRS_SJIS", &PAIRS_SJIS),
            ("PAIRS_EUC_JP", &PAIRS_EUC_JP),
            ("PAIRS_EUC_KR", &PAIRS_EUC_KR),
            ("PAIRS_BIG5", &PAIRS_BIG5),
            ("PAIRS_GB_18030", &PAIRS_GB_18030),
        ];
        for table in LATIN_TRIGRAMS {
            tables.push(("LATIN_TRIGRAM", table.as_slice()));
        }
        for table in CENTRAL_TRIGRAMS {
            tables.push(("CENTRAL_TRIGRAM", table.as_slice()));
        }

        for (name, table) in tables {
            for pair in table.windows(2) {
                assert!(
                    pair[0] < pair[1],
                    "table {name} is not strictly sorted at {:#x} >= {:#x}",
                    pair[0],
                    pair[1]
                );
            }
        }
    }

    #[test]
    fn confidence_threshold_requires_strictly_above_50() {
        assert_eq!(detect_charset(b""), None);
        assert_eq!(detect_charset(b"the\xFEx"), None);
        assert_eq!(detect_charset(b"the\xFE"), Some("ISO-8859-1"));
        assert_eq!(detect_charset(b"\x80\x90\x00\xFF\x05\x01\x0E"), None);
    }

    #[test]
    fn unicode_recognition_distinguishes_byte_order_width_and_split_utf8() {
        // Go handlers.go:348 runs utf8.Valid first, so ASCII+NUL UTF-32 without BOM is utf-8
        // in detect_charset, while raw saintfish/chardet recognizes UTF-32LE/BE.
        let utf32le_ascii = b"a\x00\x00\x00b\x00\x00\x00c\x00\x00\x00d\x00\x00\x00";
        let utf32be_ascii = b"\x00\x00\x00a\x00\x00\x00b\x00\x00\x00c\x00\x00\x00d";
        assert_eq!(detect_charset(utf32le_ascii), Some("utf-8"));
        assert_eq!(detect_charset(utf32be_ascii), Some("utf-8"));
        assert_eq!(detect_chardet(utf32le_ascii), Some("UTF-32LE"));
        assert_eq!(detect_chardet(utf32be_ascii), Some("UTF-32BE"));

        // Non-ASCII UTF-32 without BOM is not valid UTF-8, so detect_charset detects UTF-32.
        assert_eq!(
            detect_charset(b"\xE9\x00\x00\x00a\x00\x00\x00b\x00\x00\x00c\x00\x00\x00"),
            Some("UTF-32LE")
        );
        assert_eq!(
            detect_charset(b"\x00\x00\x00\xE9\x00\x00\x00a\x00\x00\x00b\x00\x00\x00c"),
            Some("UTF-32BE")
        );

        assert_eq!(detect_charset(b"a\x00\x00\x00"), Some("utf-8"));
        assert_eq!(detect_charset(b"a\x00\x00\x00ordinary text"), Some("utf-8"));
        assert_eq!(detect_chardet(b"a\x00\x00\x00ordinary text"), None);

        assert_eq!(
            detect_charset(b"\xFF\xFE\x00\x00a\x00\x00\x00"),
            Some("UTF-32LE")
        );
        assert_eq!(
            detect_charset(b"\x00\x00\xFE\xFF\x00\x00\x00a"),
            Some("UTF-32BE")
        );
        assert_eq!(detect_charset(b"\xFF\xFEa\x00"), Some("UTF-16LE"));
        assert_eq!(detect_charset(b"\xFE\xFF\x00a"), Some("UTF-16BE"));
        assert_eq!(detect_charset(b"\xC3\xA1\xC3\xA1\xC3"), Some("UTF-8"));
        assert_eq!(
            detect_charset(b"\xC3\xA1\xC3\xA1\xC3\xA1\xC3\xA1\xC3"),
            Some("UTF-8")
        );
        assert_eq!(
            detect_charset(b"\xC3\xA1\xC3\xA1\xC3\xA1\xC3\xA1\xF4\x90"),
            None
        );
        assert_eq!(detect_charset(b"\xC3"), None);

        // Split multi-byte UTF-8 sequence right at the 512-byte sniff boundary.
        let mut split_utf8 = vec![b'a'; 510];
        split_utf8.extend_from_slice(&[0xE4, 0xB8]);
        assert_eq!(detect_charset(&split_utf8), Some("utf-8"));

        // Truncated UTF-8 sequence before 512 bytes with no prior multi-byte chars.
        let mut truncated_before_512 = vec![b'a'; 500];
        truncated_before_512.extend_from_slice(&[0xE4, 0xB8]);
        assert_eq!(detect_charset(&truncated_before_512), None);

        // Invalid bytes past SNIFF_LEN (512 bytes) are ignored.
        let mut invalid_after_512 = vec![b'a'; 512];
        invalid_after_512.extend_from_slice(&[0xFF, 0xFE, 0x00]);
        assert_eq!(detect_charset(&invalid_after_512), Some("utf-8"));
    }

    #[test]
    fn single_byte_models_distinguish_scripts_code_pages_and_c1_punctuation() {
        assert_eq!(
            detect_charset(b"\x93This is the first of the pages\x94"),
            Some("windows-1252")
        );
        assert_eq!(
            detect_charset(b"Ceci est le texte de la premi\xE8re page"),
            Some("ISO-8859-1")
        );
        assert_eq!(
            detect_charset(b"\xDD\xF2\xEE \xF2\xE5\xEA\xF1\xF2 \xED\xE0"),
            Some("windows-1251")
        );
        assert_eq!(
            detect_charset(b"\xFC\xD4\xCF \xD4\xC5\xCB\xD3\xD4 \xCE\xC1"),
            Some("KOI8-R")
        );
        assert_eq!(
            detect_charset(b"\xE6\xE4 \xE4\xE5\xE0 \xE4\xF1\xF4"),
            Some("ISO-8859-8-I")
        );
        assert_eq!(
            detect_charset(b"To jest polski tekst do sprawdzenia dzia\xB3ania"),
            Some("ISO-8859-2")
        );
        assert_eq!(
            detect_charset(b"Gr\xF6\xDFe, Stra\xDFe, \xFCber, \xF6ffentlich, \xE4rgerlich."),
            Some("ISO-8859-1")
        );
        assert_eq!(
            detect_charset(
                b"L'\xE9t\xE9 est tr\xE8s agr\xE9able \xE0 Paris, o\xF9 les caf\xE9s sont pleins."
            ),
            Some("ISO-8859-1")
        );
        // EBCDIC Hebrew uses 0x40 as word space.
        assert_eq!(
            detect_chardet(b"\x40\x45\x46\x41\x40\x45\x51\x40\x45\x56\x40"),
            Some("IBM424_rtl")
        );
    }

    #[test]
    fn iso_2022_designations_distinguish_escapes_from_ansi_and_utf8() {
        // 7-bit ISO-2022 is valid UTF-8 so detect_charset returns utf-8 (matching handlers.go:348),
        // while detect_chardet recognizes the ISO-2022 designation directly.
        assert_eq!(detect_charset(b"\x1B\x24BF|K\\8l\x1B(B"), Some("utf-8"));
        assert_eq!(
            detect_chardet(b"\x1B\x24BF|K\\8l\x1B(B"),
            Some("ISO-2022-JP")
        );
        assert_eq!(
            detect_chardet(b"\x1B\x24)C\x0EGQ19>n\x0F"),
            Some("ISO-2022-KR")
        );
        assert_eq!(
            detect_chardet(b"\x1B\x24)A\x0EVP9z\x0F"),
            Some("ISO-2022-CN")
        );

        // Reset-only and ANSI SGR escape sequences do not trigger ISO-2022.
        assert_eq!(detect_charset(b"\x1B(Breset"), Some("utf-8"));
        assert_eq!(detect_chardet(b"\x1B(Breset"), None);
        assert_eq!(detect_charset(b"\x1B[31mred\x1B[0m"), Some("utf-8"));
        assert_eq!(detect_chardet(b"\x1B[31mred\x1B[0m"), None);

        // Valid UTF-8 with ISO-2022 escapes still prefers UTF-8.
        assert_eq!(detect_charset(b"\x1B\x24B\xC3\xA1\x1B(B"), Some("utf-8"));
        assert_eq!(detect_chardet(b"\x1B\x24B\xC3\xA1\x1B(B"), Some("UTF-8"));

        // Non-UTF-8 byte inside ISO-2022-JP falls through to chardet -> ISO-2022-JP.
        assert_eq!(detect_charset(b"\x1B\x24B\xFF\x1B(B"), Some("ISO-2022-JP"));
    }

    #[test]
    fn multibyte_pair_boundary_disqualification_and_cjk_models() {
        // Complete Shift_JIS pairs at the boundary: 11 pairs pass (> 10), 10 pairs do not.
        let sjis_11 =
            b"\x82\xB1\x82\xF1\x82\xC9\x82\xBF\x82\xCD\x81B\x93\xFA\x96{\x8C\xEA\x82\xCC\x95\xB6";
        assert_eq!(detect_charset(sjis_11), Some("Shift_JIS"));
        assert_eq!(detect_charset(&sjis_11[..21]), None);

        // Illegal lead/trail sequences disqualify their encoding.
        let bad_sjis = b"\xFF@\x82\xB1\x82\xF1\x82\xC9\x82\xBF\x82\xCD\x81B\x93\xFA\x96{\x8C\xEA\x82\xCC\x95\xB6 ";
        assert_eq!(detect_charset(bad_sjis), None);

        let bad_euc_jp = b"\x90\xA1\xA4\xB3\xA4\xF3\xA4\xCB\xA4\xC1\xA4\xCF\xA1\xA3\xC6\xFC\xCB\xDC\xB8\xEC\xA4\xCE\xCA\xB8\xBE\xCF\xA4\xC7\xA4\xB9\xA4\xB3\xA4\xF3\xA4\xCB\xA4\xC1\xA4\xCF\xA1\xA3\xC6\xFC\xCB\xDC\xB8\xEC\xA4\xCE\xCA\xB8\xBE\xCF\xA4\xC7\xA4\xB9 ";
        let detected = detect_charset(bad_euc_jp);
        assert_ne!(detected, Some("EUC-JP"));
        assert_ne!(detected, Some("Big5"));

        let bad_euc_kr = b"\x8F\xA1\xA1\xC0\xCC\xB0\xCD\xC0\xBA \xC7\xD1\xB1\xB9\xBE\xEE\xB7\xCE \xC0\xDB\xBC\xBA\xB5\xC8 \xB9\xAE\xBC\xAD\xC0\xD4\xB4\xCF\xB4\xD9 ";
        assert_eq!(detect_charset(bad_euc_kr), None);

        let bad_gb18030 = b"\xFF@\xD5\xE2\xCA\xC7\xD2\xBB\xB8\xF6\xD6\xD0\xCE\xC4\xB5\xC4\xB2\xE2\xCA\xD4\xCE\xC4\xBC\xFE\xA3\xAC ";
        assert_eq!(detect_charset(bad_gb18030), None);

        // Valid CJK samples across all five multibyte models.
        let shift_jis = b"\x82\xB1\x82\xEA\x82\xCD\x93\xFA\x96{\x8C\xEA\x82\xCC\x95\xB6\x8F\xCD\x82\xC5\x82\xB7\x81B\x93\xFA\x96{\x8C\xEA\x82\xCC";
        assert_eq!(detect_charset(shift_jis), Some("Shift_JIS"));

        let euc_jp = b"\x8F\xB0\xA1\xA4\xB3\xA4\xEC\xA4\xCF\xC6\xFC\xCB\xDC\xB8\xEC\xA4\xCE\xCA\xB8\xBE\xCF\xA4\xC7\xA4\xB9\xA1\xA3\xC6\xFC\xCB\xDC\xB8\xEC\xA4\xCE";
        assert_eq!(detect_charset(euc_jp), Some("EUC-JP"));

        let euc_kr = b"\xC0\xCC\xB0\xCD\xC0\xBA \xC7\xD1\xB1\xB9\xBE\xEE\xB7\xCE \xC0\xDB\xBC\xBA\xB5\xC8 \xB9\xAE\xBC\xAD\xC0\xD4\xB4\xCF\xB4";
        assert_eq!(detect_charset(euc_kr), Some("EUC-KR"));

        let gb18030 = b"\x949\xFC6\xD5\xE2\xCA\xC7\xD2\xBB\xB8\xF6\xD6\xD0\xCE\xC4\xB5\xC4\xB2\xE2\xCA\xD4\xCE\xC4\xBC\xFE\xA3\xAC\xCE\xD2\xC3\xC7\xB5\xC4\xB9\xA4";
        assert_eq!(detect_charset(gb18030), Some("GB18030"));

        let big5 = b"\xB3o\xACO\xA4@\xAD\xD3\xA4\xA4\xA4\xE5\xAA\xBA\xB4\xFA\xB8\xD5\xA4\xE5\xA5\xF3\xA1A\xA7\xDA\xAD\xCC\xAA\xBA\xA4u";
        assert_eq!(detect_charset(big5), Some("Big5"));
    }

    #[test]
    fn european_corpus_and_high_byte_binary_are_not_misclassified() {
        assert_eq!(detect_charset(b"na\xEFve"), None);
        assert_eq!(
            detect_charset(b"\xC0 PARIS, LES CAF\xC9S SONT TR\xC8S AGR\xC9ABLES EN \xC9T\xC9."),
            Some("ISO-8859-1")
        );
        assert_eq!(
            detect_charset(b"GR\xD6SSE UND STRASSE IN DER STADT SIND SEHR SCH\xD6N."),
            Some("ISO-8859-1")
        );
        assert_eq!(
            detect_charset(b"EL NI\xD1O EST\xC1 EN LA CASA CON LOS PADRES DE LA CIUDAD."),
            Some("ISO-8859-1")
        );
        assert_eq!(detect_charset(b"10\xB0C, 20\xB0C, 30\xB0C, 40\xB0C"), None);
        assert_eq!(detect_charset(b"\xABhello\xBB \xABworld\xBB"), None);
        assert_eq!(detect_charset(b"1\xBD cups"), None);
        assert_eq!(
            detect_charset(b"1\xBD cups, 2\xBD cups"),
            Some("ISO-8859-2")
        );
        assert_eq!(detect_charset(b"x\xB2 + y\xB2"), Some("ISO-8859-1"));
        assert_eq!(detect_charset(b"\xA91\xA92"), None);
        assert_eq!(detect_charset(b"\xA71\xA72"), None);
        assert_eq!(detect_charset(b"\x921\x922"), None);

        assert_eq!(detect_charset(b"\x89PNG\r\n\x1A\n\x00\x00\x00\rIHDR"), None);
        assert_eq!(detect_charset(&[0x00, 0x81, 0x8D, 0xFF, 0x03, 0x90]), None);
        assert_eq!(detect_charset(&[0xFF, 0xFF, 0xFF, 0xFF]), None);
        assert_eq!(detect_charset(&[0xA1, 0xA2, 0xA3, 0xA4, 0xA5, 0xA6]), None);
        assert_eq!(detect_charset(&[0xDE, 0xAD, 0xBE, 0xEF]), None);
        assert_eq!(detect_charset(&[0xC1, 0xC2, 0xC3, 0xC4, 0xC5, 0xC6]), None);
        assert_eq!(detect_charset(&[0xE1, 0xE2, 0xE3, 0xE4, 0xE5, 0xE6]), None);
        assert_eq!(detect_charset(b"\xFF\xFF\xFF\xFFq"), None);
        // In saintfish/chardet, MAP_8859_2 maps 0xFF to space, so "\xFF\xFF\xFF\xFFa"
        // collapses to " a " (1/3 trigram hit in CS/HU/RO -> confidence 98).
        assert_eq!(detect_charset(b"\xFF\xFF\xFF\xFFa"), Some("ISO-8859-2"));
    }
}
