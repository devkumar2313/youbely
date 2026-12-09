package main

import (
    "crypto/rand"
    "encoding/hex"
    "fmt"
    "io"
    "mime"
    "net/http"
    "os"
	"bytes"
	"encoding/json"
	"math"
	"os/exec"
	"context"
	"time"
	"strings"
    "github.com/aws/aws-sdk-go-v2/aws"
    "github.com/aws/aws-sdk-go-v2/service/s3"
    "github.com/bootdotdev/learn-file-storage-s3-golang-starter/internal/auth"
    "github.com/google/uuid"
	"github.com/bootdotdev/learn-file-storage-s3-golang-starter/internal/database"
)

func (cfg *apiConfig) handlerUploadVideo(w http.ResponseWriter, r *http.Request) {
    // 1. Limit upload size to 1 GB
    r.Body = http.MaxBytesReader(w, r.Body, 1<<30)

    videoIDString := r.PathValue("videoID")
    videoID, err := uuid.Parse(videoIDString)
    if err != nil {
        respondWithError(w, http.StatusBadRequest, "Invalid ID", err)
        return
    }

    token, err := auth.GetBearerToken(r.Header)
    if err != nil {
        respondWithError(w, http.StatusUnauthorized, "Couldn't find JWT", err)
        return
    }

    userID, err := auth.ValidateJWT(token, cfg.jwtSecret)
    if err != nil {
        respondWithError(w, http.StatusUnauthorized, "Couldn't validate JWT", err)
        return
    }

    // Get video metadata and check ownership
    video, err := cfg.db.GetVideo(videoID)
    if err != nil {
        respondWithError(w, http.StatusNotFound, "Video not found", err)
        return
    }
    if video.UserID != userID {
        respondWithError(w, http.StatusUnauthorized, "Not authorized to update this video", nil)
        return
    }

    // Parse form file
    file, header, err := r.FormFile("video")
    if err != nil {
        respondWithError(w, http.StatusBadRequest, "Unable to parse form file", err)
        return
    }
    defer file.Close()

    // Validate MIME type
    mediaType, _, err := mime.ParseMediaType(header.Header.Get("Content-Type"))
    if err != nil || mediaType != "video/mp4" {
        respondWithError(w, http.StatusBadRequest, "Invalid file type, must be video/mp4", nil)
        return
    }

    // Create temporary file on disk
    tempFile, err := os.CreateTemp("", "tubely-upload.mp4")
    if err != nil {
        respondWithError(w, http.StatusInternalServerError, "Could not create temp file", err)
        return
    }
    defer os.Remove(tempFile.Name())
    defer tempFile.Close()

    // Copy data to temp file and seek back to start
    if _, err := io.Copy(tempFile, file); err != nil {
        respondWithError(w, http.StatusInternalServerError, "Could not write to temp file", err)
        return
    }
    if _, err := tempFile.Seek(0, io.SeekStart); err != nil {
        respondWithError(w, http.StatusInternalServerError, "Could not seek temp file", err)
        return
    }

    // Process the video for fast start
    processedFilePath, err := processVideoForFastStart(tempFile.Name())
    if err != nil {
        respondWithError(w, http.StatusInternalServerError, "Error processing video", err)
        return
    }
    defer os.Remove(processedFilePath)

    // Open the processed file
    processedFile, err := os.Open(processedFilePath)
    if err != nil {
        respondWithError(w, http.StatusInternalServerError, "Error opening processed video", err)
        return
    }
    defer processedFile.Close()

    // Generate a 32-byte random hex string for the filename
    randBytes := make([]byte, 32)
    if _, err := rand.Read(randBytes); err != nil {
        respondWithError(w, http.StatusInternalServerError, "Error generating random bytes", err)
        return
    }
    baseKey := hex.EncodeToString(randBytes) + ".mp4"

    // Get aspect ratio from the PROCESSED file
    ratio, err := getVideoAspectRatio(processedFilePath)
    if err != nil {
        respondWithError(w, http.StatusInternalServerError, "Error getting aspect ratio", err)
        return
    }

    // Determine prefix
    prefix := "other"
    if ratio == "16:9" {
        prefix = "landscape"
    } else if ratio == "9:16" {
        prefix = "portrait"
    }

    // Add prefix to the final key
    fileKey := fmt.Sprintf("%s/%s", prefix, baseKey)

    // Upload the PROCESSED file to S3
    _, err = cfg.s3Client.PutObject(r.Context(), &s3.PutObjectInput{
        Bucket:      aws.String(cfg.s3Bucket),
        Key:         aws.String(fileKey),
        Body:        processedFile,
        ContentType: aws.String(mediaType),
    })
    if err != nil {
        respondWithError(w, http.StatusInternalServerError, "Error uploading to S3", err)
        return
    }

    // Update database with the full CloudFront URL
    videoURL := fmt.Sprintf("%s/%s", cfg.s3CfDistribution, fileKey)
    video.VideoURL = &videoURL

    if err := cfg.db.UpdateVideo(video); err != nil {
        respondWithError(w, http.StatusInternalServerError, "Error updating video record", err)
        return
    }

    // Respond directly with the updated video object (no signing needed)
    respondWithJSON(w, http.StatusOK, video)
}



func getVideoAspectRatio(filePath string) (string, error) {
    cmd := exec.Command("ffprobe", "-v", "error", "-print_format", "json", "-show_streams", filePath)
    var stdout bytes.Buffer
    cmd.Stdout = &stdout

    if err := cmd.Run(); err != nil {
        return "", fmt.Errorf("ffprobe error: %v", err)
    }

    type streamInfo struct {
        Streams []struct {
            Width  int `json:"width"`
            Height int `json:"height"`
        } `json:"streams"`
    }

    var info streamInfo
    if err := json.Unmarshal(stdout.Bytes(), &info); err != nil {
        return "", fmt.Errorf("could not parse ffprobe output: %v", err)
    }

    if len(info.Streams) == 0 {
        return "", fmt.Errorf("no video streams found")
    }

    width := info.Streams[0].Width
    height := info.Streams[0].Height

    // Calculate ratio with a small tolerance for rounding differences
    ratio := float64(width) / float64(height)
    if math.Abs(ratio-16.0/9.0) < 0.1 {
        return "16:9", nil
    } else if math.Abs(ratio-9.0/16.0) < 0.1 {
        return "9:16", nil
    }
    return "other", nil
}

func processVideoForFastStart(filePath string) (string, error) {
    outputPath := filePath + ".processing"
    
    cmd := exec.Command("ffmpeg", "-i", filePath, "-c", "copy", "-movflags", "faststart", "-f", "mp4", outputPath)
    
    if err := cmd.Run(); err != nil {
        return "", fmt.Errorf("error processing video for fast start: %v", err)
    }
    
    return outputPath, nil
}
func generatePresignedURL(s3Client *s3.Client, bucket, key string, expireTime time.Duration) (string, error) {
    presignClient := s3.NewPresignClient(s3Client)
    
    presignReq, err := presignClient.PresignGetObject(context.Background(), &s3.GetObjectInput{
        Bucket: aws.String(bucket),
        Key:    aws.String(key),
    }, s3.WithPresignExpires(expireTime))
    
    if err != nil {
        return "", fmt.Errorf("error generating presigned url: %v", err)
    }
    
    return presignReq.URL, nil
}
func (cfg *apiConfig) dbVideoToSignedVideo(video database.Video) (database.Video, error) {
    if video.VideoURL == nil {
        return video, nil
    }

    parts := strings.Split(*video.VideoURL, ",")
    if len(parts) != 2 {
        // Not a bucket,key format (perhaps an old video), just return as-is
        return video, nil
    }

    bucket := parts[0]
    key := parts[1]

    // Generate a URL that expires in 5 minutes (or however long you prefer)
    url, err := generatePresignedURL(cfg.s3Client, bucket, key, 5*time.Minute)
    if err != nil {
        return video, err
    }

    video.VideoURL = &url
    return video, nil
}